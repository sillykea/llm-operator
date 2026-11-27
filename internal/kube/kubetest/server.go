// Package kubetest is an in-memory Kubernetes API server for tests. It
// implements the parts of the API the operator uses, with the semantics
// that matter to it: resourceVersions and optimistic concurrency, label
// selectors, server-side apply that leaves other fields alone, status as a
// subresource that apply cannot touch, generation bumps on spec changes,
// discovery, and watches that can be expired with a 410.
package kubetest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sillykea/llm-operator/internal/kube"
)

type key struct{ gv, resource, namespace, name string }

// uid is unique per object, as real UIDs are: an object and its owner can
// share a namespace and name but never a UID.
func uid(k key) string { return fmt.Sprintf("uid-%s-%s-%s", k.resource, k.namespace, k.name) }

type event struct {
	rv  int
	typ string
	k   key
	obj kube.Object
}

// Server is the fake API server. Close it when done.
type Server struct {
	*httptest.Server

	mu        sync.Mutex
	rv        int
	objects   map[key]kube.Object
	served    map[string]map[string]bool // gv path -> resources
	log       []event
	notify    chan struct{}
	minRV     int // watches asking for an older resourceVersion get 410 Gone
	applies   map[key]int
	ApplyHook func(kube.Object) error // optional: fail applies in tests
}

// New starts a server that serves the given resources.
func New(resources ...kube.Resource) *Server {
	s := &Server{
		objects: map[key]kube.Object{},
		served:  map[string]map[string]bool{},
		applies: map[key]int{},
		notify:  make(chan struct{}),
	}
	for _, r := range resources {
		s.Serve(r)
	}
	s.Server = httptest.NewServer(http.HandlerFunc(s.handle))
	return s
}

// Serve adds a resource, as if its CRD were installed.
func (s *Server) Serve(r kube.Resource) {
	s.mu.Lock()
	defer s.mu.Unlock()
	gv := r.GroupVersionPath()
	if s.served[gv] == nil {
		s.served[gv] = map[string]bool{}
	}
	s.served[gv][r.Resource] = true
}

// Client returns a client for the server.
func (s *Server) Client() *kube.Client { return kube.New(s.URL, s.Server.Client()) }

// Put stores obj directly, as a user's kubectl apply would.
func (s *Server) Put(r kube.Resource, obj kube.Object) kube.Object {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := key{r.GroupVersionPath(), r.Resource, kube.Namespace(obj), kube.Name(obj)}
	obj = clone(obj)
	old, exists := s.objects[k]
	meta := obj["metadata"].(kube.Object)
	if exists {
		om := old["metadata"].(kube.Object)
		meta["uid"], meta["creationTimestamp"], meta["generation"] = om["uid"], om["creationTimestamp"], om["generation"]
		if g, _ := om["generation"].(float64); !reflect.DeepEqual(old["spec"], obj["spec"]) {
			meta["generation"] = g + 1
		}
		if _, ok := obj["status"]; !ok && old["status"] != nil {
			obj["status"] = old["status"]
		}
	} else {
		meta["uid"] = uid(k)
		if meta["creationTimestamp"] == nil { // tests may set it to order objects
			meta["creationTimestamp"] = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)
		}
		meta["generation"] = float64(1)
	}
	s.store(k, obj, map[bool]string{true: "MODIFIED", false: "ADDED"}[exists])
	return clone(obj)
}

// Get returns a stored object, or nil.
func (s *Server) Get(r kube.Resource, namespace, name string) kube.Object {
	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.objects[key{r.GroupVersionPath(), r.Resource, namespace, name}]
	if o == nil {
		return nil
	}
	return clone(o)
}

// Names lists the stored objects of a resource as namespace/name.
func (s *Server) Names(r kube.Resource) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for k := range s.objects {
		if k.gv == r.GroupVersionPath() && k.resource == r.Resource {
			out = append(out, k.namespace+"/"+k.name)
		}
	}
	sort.Strings(out)
	return out
}

// Applies counts server-side applies to one object.
func (s *Server) Applies(r kube.Resource, namespace, name string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.applies[key{r.GroupVersionPath(), r.Resource, namespace, name}]
}

// SetStatus replaces an object's status, as a controller such as the
// Deployment controller would.
func (s *Server) SetStatus(r kube.Resource, namespace, name string, status kube.Object) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := key{r.GroupVersionPath(), r.Resource, namespace, name}
	obj := s.objects[k]
	if obj == nil {
		panic("SetStatus: no such object " + namespace + "/" + name)
	}
	obj = clone(obj)
	obj["status"] = clone(status)
	s.store(k, obj, "MODIFIED")
}

// Delete removes an object and the ones it owns, like the garbage collector.
func (s *Server) Delete(r kube.Resource, namespace, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.delete(key{r.GroupVersionPath(), r.Resource, namespace, name})
}

// ExpireWatches makes every watch from a resourceVersion before now fail
// with 410 Gone, as after etcd compaction.
func (s *Server) ExpireWatches() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rv++ // a list after this point starts from a version that is still valid
	s.minRV = s.rv
	close(s.notify)
	s.notify = make(chan struct{})
}

func (s *Server) store(k key, obj kube.Object, typ string) {
	s.rv++
	obj["metadata"].(kube.Object)["resourceVersion"] = strconv.Itoa(s.rv)
	s.objects[k] = obj
	s.log = append(s.log, event{rv: s.rv, typ: typ, k: k, obj: clone(obj)})
	close(s.notify)
	s.notify = make(chan struct{})
}

func (s *Server) delete(k key) {
	obj, ok := s.objects[k]
	if !ok {
		return
	}
	delete(s.objects, k)
	s.rv++
	s.log = append(s.log, event{rv: s.rv, typ: "DELETED", k: k, obj: obj})
	close(s.notify)
	s.notify = make(chan struct{})
	uid := obj["metadata"].(kube.Object)["uid"]
	for ok2, o := range s.objects {
		refs, _ := o["metadata"].(kube.Object)["ownerReferences"].([]any)
		for _, ref := range refs {
			if ref.(kube.Object)["uid"] == uid {
				s.delete(ok2)
				break
			}
		}
	}
}

type route struct {
	gv, resource, namespace, name, sub string
}

// parse splits /api/v1/namespaces/ns/res/name/status and friends.
func parse(path string) (route, bool) {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	var r route
	switch {
	case len(parts) >= 2 && parts[0] == "api":
		r.gv, parts = "/api/"+parts[1], parts[2:]
	case len(parts) >= 3 && parts[0] == "apis":
		r.gv, parts = "/apis/"+parts[1]+"/"+parts[2], parts[3:]
	default:
		return r, false
	}
	if len(parts) >= 2 && parts[0] == "namespaces" {
		r.namespace, parts = parts[1], parts[2:]
	}
	if len(parts) == 0 {
		return r, true // discovery
	}
	r.resource = parts[0]
	if len(parts) > 1 {
		r.name = parts[1]
	}
	if len(parts) > 2 {
		r.sub = parts[2]
	}
	return r, true
}

func (s *Server) handle(w http.ResponseWriter, req *http.Request) {
	rt, ok := parse(req.URL.Path)
	if !ok {
		status(w, 404, "NotFound", "no route "+req.URL.Path)
		return
	}
	s.mu.Lock()
	resources := s.served[rt.gv]
	s.mu.Unlock()
	if rt.resource == "" {
		if resources == nil {
			status(w, 404, "NotFound", "the server could not find the requested resource")
			return
		}
		var list []kube.Object
		for name := range resources {
			list = append(list, kube.Object{"name": name})
		}
		writeJSON(w, kube.Object{"resources": list})
		return
	}
	if !resources[rt.resource] {
		status(w, 404, "NotFound", "the server could not find the requested resource")
		return
	}
	k := key{rt.gv, rt.resource, rt.namespace, rt.name}

	switch {
	case req.Method == http.MethodGet && rt.name == "" && req.URL.Query().Get("watch") == "true":
		s.watch(w, req, rt)
	case req.Method == http.MethodGet && rt.name == "":
		s.list(w, req, rt)
	case req.Method == http.MethodGet:
		s.mu.Lock()
		obj := s.objects[k]
		s.mu.Unlock()
		if obj == nil {
			status(w, 404, "NotFound", rt.resource+" "+rt.name+" not found")
			return
		}
		writeJSON(w, obj)
	case req.Method == http.MethodPatch && rt.sub == "status":
		s.patchStatus(w, req, k)
	case req.Method == http.MethodPatch:
		s.apply(w, req, k)
	case req.Method == http.MethodPost:
		s.create(w, req, rt)
	case req.Method == http.MethodPut:
		s.update(w, req, k)
	case req.Method == http.MethodDelete:
		s.mu.Lock()
		_, exists := s.objects[k]
		s.delete(k)
		s.mu.Unlock()
		if !exists {
			status(w, 404, "NotFound", rt.resource+" "+rt.name+" not found")
			return
		}
		writeJSON(w, kube.Object{"status": "Success"})
	default:
		status(w, 405, "MethodNotAllowed", req.Method)
	}
}

func matches(obj kube.Object, selector string) bool {
	if selector == "" {
		return true
	}
	for _, term := range strings.Split(selector, ",") {
		k, v, _ := strings.Cut(term, "=")
		if kube.Label(obj, k) != v {
			return false
		}
	}
	return true
}

func (s *Server) list(w http.ResponseWriter, req *http.Request, rt route) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sel := req.URL.Query().Get("labelSelector")
	var items []kube.Object
	var keys []key
	for k := range s.objects {
		if k.gv == rt.gv && k.resource == rt.resource && (rt.namespace == "" || k.namespace == rt.namespace) && matches(s.objects[k], sel) {
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].namespace+"/"+keys[i].name < keys[j].namespace+"/"+keys[j].name })
	for _, k := range keys {
		items = append(items, s.objects[k])
	}
	writeJSON(w, kube.Object{"metadata": kube.Object{"resourceVersion": strconv.Itoa(s.rv)}, "items": items})
}

func (s *Server) watch(w http.ResponseWriter, req *http.Request, rt route) {
	from, _ := strconv.Atoi(req.URL.Query().Get("resourceVersion"))
	sel := req.URL.Query().Get("labelSelector")
	s.mu.Lock()
	if from < s.minRV {
		s.mu.Unlock()
		status(w, 410, "Expired", "too old resource version")
		return
	}
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	flusher := w.(http.Flusher)
	flusher.Flush()
	enc := json.NewEncoder(w)
	last := from
	for {
		s.mu.Lock()
		if last < s.minRV {
			s.mu.Unlock()
			_ = enc.Encode(kube.Object{"type": "ERROR", "object": kube.Object{"code": 410, "reason": "Expired", "message": "too old resource version"}})
			flusher.Flush()
			return
		}
		var pending []event
		for _, e := range s.log {
			if e.rv > last && e.k.gv == rt.gv && e.k.resource == rt.resource &&
				(rt.namespace == "" || e.k.namespace == rt.namespace) && matches(e.obj, sel) {
				pending = append(pending, e)
			}
		}
		if len(s.log) > 0 {
			last = max(last, s.log[len(s.log)-1].rv)
		}
		wait := s.notify
		s.mu.Unlock()
		for _, e := range pending {
			_ = enc.Encode(kube.Object{"type": e.typ, "object": e.obj})
		}
		flusher.Flush()
		select {
		case <-wait:
		case <-req.Context().Done():
			return
		}
	}
}

func (s *Server) apply(w http.ResponseWriter, req *http.Request, k key) {
	if ct := req.Header.Get("Content-Type"); ct != "application/apply-patch+yaml" {
		status(w, 415, "UnsupportedMediaType", "this fake only supports server-side apply patches, got "+ct)
		return
	}
	if req.URL.Query().Get("fieldManager") == "" {
		status(w, 422, "Invalid", "fieldManager is required for apply")
		return
	}
	var obj kube.Object
	if err := json.NewDecoder(req.Body).Decode(&obj); err != nil {
		status(w, 400, "BadRequest", err.Error())
		return
	}
	if s.ApplyHook != nil {
		if err := s.ApplyHook(obj); err != nil {
			status(w, 422, "Invalid", err.Error())
			return
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.applies[k]++
	old := s.objects[k]
	merged := kube.Object{}
	typ := "ADDED"
	if old != nil {
		merged = clone(old)
		typ = "MODIFIED"
	} else {
		merged["metadata"] = kube.Object{
			"uid":               uid(k),
			"creationTimestamp": time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339),
			"generation":        float64(1),
		}
	}
	// Apply cannot change status: that goes through the subresource.
	delete(obj, "status")
	mergeInto(merged, obj)
	if old != nil && !reflect.DeepEqual(old["spec"], merged["spec"]) {
		m := merged["metadata"].(kube.Object)
		m["generation"] = m["generation"].(float64) + 1
	}
	if old != nil && reflect.DeepEqual(stripRV(old), stripRV(merged)) {
		writeJSON(w, old) // no-op apply: no new resourceVersion, no event
		return
	}
	s.store(k, merged, typ)
	// The garbage collector deletes objects whose owner no longer exists,
	// such as one applied by a reconcile that raced its owner's deletion.
	if s.orphaned(merged) {
		s.delete(k)
	}
	writeJSON(w, merged)
}

func (s *Server) orphaned(obj kube.Object) bool {
	refs, _ := obj["metadata"].(kube.Object)["ownerReferences"].([]any)
	if len(refs) == 0 {
		return false
	}
	for _, ref := range refs {
		uid := ref.(kube.Object)["uid"]
		for _, o := range s.objects {
			if o["metadata"].(kube.Object)["uid"] == uid {
				return false
			}
		}
	}
	return true
}

func (s *Server) patchStatus(w http.ResponseWriter, req *http.Request, k key) {
	var patch kube.Object
	if err := json.NewDecoder(req.Body).Decode(&patch); err != nil {
		status(w, 400, "BadRequest", err.Error())
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.objects[k]
	if old == nil {
		status(w, 404, "NotFound", k.name+" not found")
		return
	}
	obj := clone(old)
	if obj["status"] == nil {
		obj["status"] = kube.Object{}
	}
	if st, ok := patch["status"].(kube.Object); ok {
		mergePatch(obj["status"].(kube.Object), st)
	}
	s.store(k, obj, "MODIFIED")
	writeJSON(w, obj)
}

func (s *Server) create(w http.ResponseWriter, req *http.Request, rt route) {
	var obj kube.Object
	if err := json.NewDecoder(req.Body).Decode(&obj); err != nil {
		status(w, 400, "BadRequest", err.Error())
		return
	}
	k := key{rt.gv, rt.resource, rt.namespace, kube.Name(obj)}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.objects[k]; exists {
		status(w, 409, "AlreadyExists", k.name+" already exists")
		return
	}
	meta := obj["metadata"].(kube.Object)
	meta["namespace"] = rt.namespace
	meta["uid"] = uid(k)
	meta["generation"] = float64(1)
	meta["creationTimestamp"] = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)
	s.store(k, obj, "ADDED")
	writeJSON(w, obj)
}

func (s *Server) update(w http.ResponseWriter, req *http.Request, k key) {
	var obj kube.Object
	if err := json.NewDecoder(req.Body).Decode(&obj); err != nil {
		status(w, 400, "BadRequest", err.Error())
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.objects[k]
	if old == nil {
		status(w, 404, "NotFound", k.name+" not found")
		return
	}
	if kube.ResourceVersion(obj) != kube.ResourceVersion(old) {
		status(w, 409, "Conflict", "the object has been modified; please apply your changes to the latest version")
		return
	}
	s.store(k, obj, "MODIFIED")
	writeJSON(w, obj)
}

// mergeInto copies src over dst, recursing into objects. Lists are
// replaced whole, which is how apply treats atomic lists.
func mergeInto(dst, src kube.Object) {
	for k, v := range src {
		if sv, ok := v.(kube.Object); ok {
			if dv, ok := dst[k].(kube.Object); ok {
				mergeInto(dv, sv)
				continue
			}
		}
		dst[k] = clone(v)
	}
}

// mergePatch is RFC 7386: null deletes, objects merge, the rest replaces.
func mergePatch(dst, patch kube.Object) {
	for k, v := range patch {
		switch pv := v.(type) {
		case nil:
			delete(dst, k)
		case kube.Object:
			dv, ok := dst[k].(kube.Object)
			if !ok {
				dv = kube.Object{}
				dst[k] = dv
			}
			mergePatch(dv, pv)
		default:
			dst[k] = clone(v)
		}
	}
}

func stripRV(o kube.Object) kube.Object {
	c := clone(o)
	delete(c["metadata"].(kube.Object), "resourceVersion")
	return c
}

func clone[T any](v T) T {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	var out T
	if err := json.Unmarshal(b, &out); err != nil {
		panic(err)
	}
	return out
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func status(w http.ResponseWriter, code int, reason, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(kube.Object{"kind": "Status", "code": code, "reason": reason, "message": msg})
}
