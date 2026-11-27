// Package kube is a small Kubernetes API client on the standard library:
// get, list, watch, server-side apply, delete and status patches on any
// resource, as JSON. It is what an operator with a handful of resource
// types needs, without client-go's dependency tree (ADR 1).
package kube

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// Resource identifies a kind of object on the API server.
type Resource struct {
	Group      string // "" for the core group
	Version    string
	Resource   string // plural, lower case
	Kind       string
	Namespaced bool
}

// APIVersion is group/version, or just the version for the core group.
func (r Resource) APIVersion() string {
	if r.Group == "" {
		return r.Version
	}
	return r.Group + "/" + r.Version
}

// GroupVersionPath is the discovery path for the resource's group version.
func (r Resource) GroupVersionPath() string {
	if r.Group == "" {
		return "/api/" + r.Version
	}
	return "/apis/" + r.Group + "/" + r.Version
}

// Path is the collection path, or the object path when name is set.
func (r Resource) Path(namespace, name string) string {
	p := r.GroupVersionPath()
	if r.Namespaced && namespace != "" {
		p += "/namespaces/" + url.PathEscape(namespace)
	}
	p += "/" + r.Resource
	if name != "" {
		p += "/" + url.PathEscape(name)
	}
	return p
}

// Object is an object as JSON, decoded into maps.
type Object = map[string]any

// Client talks to one API server.
type Client struct {
	base  string
	http  *http.Client
	token string
}

// InCluster builds a client from the service account mounted into the pod.
func InCluster() (*Client, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, errors.New("not running in a cluster: KUBERNETES_SERVICE_HOST is not set")
	}
	const sa = "/var/run/secrets/kubernetes.io/serviceaccount/"
	ca, err := os.ReadFile(sa + "ca.crt")
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("no certificates in the service account CA bundle")
	}
	c := New("https://"+net.JoinHostPort(host, port), &http.Client{
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}},
	})
	c.token = sa + "token"
	return c, nil
}

// New builds a client for base, for example a `kubectl proxy` address.
func New(base string, hc *http.Client) *Client {
	if hc == nil {
		hc = &http.Client{}
	}
	return &Client{base: strings.TrimRight(base, "/"), http: hc}
}

// StatusError is an error status from the API server.
type StatusError struct {
	Code    int
	Reason  string
	Message string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("kubernetes API: %d %s: %s", e.Code, e.Reason, e.Message)
}

func code(err error) int {
	var se *StatusError
	if errors.As(err, &se) {
		return se.Code
	}
	return 0
}

// IsNotFound reports a 404.
func IsNotFound(err error) bool { return code(err) == http.StatusNotFound }

// IsConflict reports a 409, such as a stale resourceVersion.
func IsConflict(err error) bool { return code(err) == http.StatusConflict }

// IsGone reports a 410: the resourceVersion a watch asked for is too old.
func IsGone(err error) bool { return code(err) == http.StatusGone }

func (c *Client) do(ctx context.Context, method, path string, query url.Values, contentType string, body []byte) (*http.Response, error) {
	u := c.base + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if c.token != "" {
		// Read on every request: the kubelet rotates projected tokens.
		tok, err := os.ReadFile(c.token)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tok)))
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		defer resp.Body.Close()
		return nil, readStatus(resp)
	}
	return resp, nil
}

func readStatus(resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var st struct {
		Reason  string `json:"reason"`
		Message string `json:"message"`
	}
	if json.Unmarshal(b, &st) != nil || st.Message == "" {
		st.Message = strings.TrimSpace(string(b))
	}
	return &StatusError{Code: resp.StatusCode, Reason: st.Reason, Message: st.Message}
}

func (c *Client) object(ctx context.Context, method, path string, query url.Values, contentType string, body []byte) (Object, error) {
	resp, err := c.do(ctx, method, path, query, contentType, body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var obj Object
	if err := json.NewDecoder(resp.Body).Decode(&obj); err != nil {
		return nil, fmt.Errorf("decode %s %s: %w", method, path, err)
	}
	return obj, nil
}

// Get returns one object.
func (c *Client) Get(ctx context.Context, r Resource, namespace, name string) (Object, error) {
	return c.object(ctx, http.MethodGet, r.Path(namespace, name), nil, "", nil)
}

// List returns the objects matching a label selector, and the list's
// resourceVersion for starting a watch. An empty namespace lists all.
func (c *Client) List(ctx context.Context, r Resource, namespace, selector string) ([]Object, string, error) {
	q := url.Values{}
	if selector != "" {
		q.Set("labelSelector", selector)
	}
	resp, err := c.do(ctx, http.MethodGet, r.Path(namespace, ""), q, "", nil)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	var list struct {
		Metadata struct {
			ResourceVersion string `json:"resourceVersion"`
		} `json:"metadata"`
		Items []Object `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return nil, "", fmt.Errorf("decode list of %s: %w", r.Resource, err)
	}
	return list.Items, list.Metadata.ResourceVersion, nil
}

// Apply creates or updates obj with server-side apply. The API server
// merges the fields this field manager sets and removes the ones it set
// before and has dropped, so the operator never overwrites fields other
// controllers own, such as the replica count KEDA's HPA manages.
func (c *Client) Apply(ctx context.Context, r Resource, obj Object, fieldManager string) (Object, error) {
	meta, _ := obj["metadata"].(Object)
	name, _ := meta["name"].(string)
	ns, _ := meta["namespace"].(string)
	if name == "" {
		return nil, errors.New("apply: object has no metadata.name")
	}
	body, err := json.Marshal(obj)
	if err != nil {
		return nil, err
	}
	q := url.Values{"fieldManager": {fieldManager}, "force": {"true"}}
	// JSON is YAML, so the apply-patch content type takes it as is.
	return c.object(ctx, http.MethodPatch, r.Path(ns, name), q, "application/apply-patch+yaml", body)
}

// PatchStatus merge-patches the status subresource.
func (c *Client) PatchStatus(ctx context.Context, r Resource, namespace, name string, status any) error {
	body, err := json.Marshal(map[string]any{"status": status})
	if err != nil {
		return err
	}
	resp, err := c.do(ctx, http.MethodPatch, r.Path(namespace, name)+"/status", nil, "application/merge-patch+json", body)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// Create creates obj and fails with a conflict if it exists.
func (c *Client) Create(ctx context.Context, r Resource, namespace string, obj Object) (Object, error) {
	body, err := json.Marshal(obj)
	if err != nil {
		return nil, err
	}
	return c.object(ctx, http.MethodPost, r.Path(namespace, ""), nil, "application/json", body)
}

// Update replaces obj. Its metadata.resourceVersion makes it fail with a
// conflict if someone else changed the object first.
func (c *Client) Update(ctx context.Context, r Resource, namespace, name string, obj Object) (Object, error) {
	body, err := json.Marshal(obj)
	if err != nil {
		return nil, err
	}
	return c.object(ctx, http.MethodPut, r.Path(namespace, name), nil, "application/json", body)
}

// Delete deletes an object, letting the garbage collector remove what it
// owns in the background. A missing object is not an error.
func (c *Client) Delete(ctx context.Context, r Resource, namespace, name string) error {
	q := url.Values{"propagationPolicy": {"Background"}}
	resp, err := c.do(ctx, http.MethodDelete, r.Path(namespace, name), q, "", nil)
	if IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// Served reports whether the API server serves the resource. The operator
// uses it to find out if KEDA and the Prometheus Operator are installed.
func (c *Client) Served(ctx context.Context, r Resource) (bool, error) {
	resp, err := c.do(ctx, http.MethodGet, r.GroupVersionPath(), nil, "", nil)
	if IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	var list struct {
		Resources []struct {
			Name string `json:"name"`
		} `json:"resources"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return false, err
	}
	for _, res := range list.Resources {
		if res.Name == r.Resource {
			return true, nil
		}
	}
	return false, nil
}

// Event is one change from a watch.
type Event struct {
	Type   string // ADDED, MODIFIED, DELETED, BOOKMARK or ERROR
	Object Object
}

// Watch streams changes after resourceVersion until the server ends the
// watch, ctx is cancelled or an error occurs. A 410 Gone, either as the
// response or as an ERROR event, is returned as an error IsGone recognises,
// and means the caller has to list again.
func (c *Client) Watch(ctx context.Context, r Resource, namespace, selector, resourceVersion string, events chan<- Event) error {
	q := url.Values{
		"watch":               {"true"},
		"allowWatchBookmarks": {"true"},
		"resourceVersion":     {resourceVersion},
		// Ask the server to end the watch after a while, so a connection
		// silently dropped by a load balancer is noticed.
		"timeoutSeconds": {fmt.Sprint(240 + time.Now().UnixNano()%60)},
	}
	if selector != "" {
		q.Set("labelSelector", selector)
	}
	resp, err := c.do(ctx, http.MethodGet, r.Path(namespace, ""), q, "", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	dec := json.NewDecoder(bufio.NewReader(resp.Body))
	for {
		var raw struct {
			Type   string `json:"type"`
			Object Object `json:"object"`
		}
		if err := dec.Decode(&raw); err != nil {
			if errors.Is(err, io.EOF) || ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		ev := Event{Type: raw.Type, Object: raw.Object}
		if ev.Type == "ERROR" {
			n, _ := ev.Object["code"].(float64)
			msg, _ := ev.Object["message"].(string)
			reason, _ := ev.Object["reason"].(string)
			return &StatusError{Code: int(n), Reason: reason, Message: msg}
		}
		select {
		case events <- ev:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Meta helpers for objects decoded into maps.

// Name returns metadata.name.
func Name(o Object) string { return nested(o, "metadata", "name") }

// Namespace returns metadata.namespace.
func Namespace(o Object) string { return nested(o, "metadata", "namespace") }

// ResourceVersion returns metadata.resourceVersion.
func ResourceVersion(o Object) string { return nested(o, "metadata", "resourceVersion") }

// Label returns one label.
func Label(o Object, key string) string { return nested(o, "metadata", "labels", key) }

func nested(o Object, path ...string) string {
	var cur any = o
	for _, p := range path {
		m, ok := cur.(Object)
		if !ok {
			return ""
		}
		cur = m[p]
	}
	s, _ := cur.(string)
	return s
}

// Int returns a nested number as an int.
func Int(o Object, path ...string) int {
	var cur any = o
	for _, p := range path {
		m, ok := cur.(Object)
		if !ok {
			return 0
		}
		cur = m[p]
	}
	f, _ := cur.(float64)
	return int(f)
}
