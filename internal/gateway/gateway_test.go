package gateway

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/sillykea/llm-operator/internal/api"
)

const base = `{
  "listen": ":8080",
  "providers": [
    {"name": "openai", "type": "openai", "base_url": "https://api.openai.com", "api_key_env": "OPENAI_API_KEY"}
  ],
  "models": {"chat-hosted": [{"provider": "openai", "model": "gpt-4o-mini"}]},
  "pii": {"mode": "route_local"}
}`

func route(key, created string, aliases ...string) Route {
	return Route{Key: key, Created: created, Provider: strings.ReplaceAll(key, "/", "-"),
		BaseURL: "http://x:8000", Model: "llama", Aliases: aliases, TimeoutSeconds: 30,
		Fallback: []api.Target{{Provider: "openai", Model: "gpt-4o-mini"}}}
}

func decode(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestMergeAddsProviderAndAliasesWithFallback(t *testing.T) {
	res, err := Merge([]byte(base), []Route{route("inference/llama", "2026-11-01T00:00:00Z", "chat-default", "chat-private")})
	if err != nil {
		t.Fatal(err)
	}
	if o := res.Outcomes["inference/llama"]; !o.Applied {
		t.Fatalf("not applied: %+v", o)
	}
	cfg := decode(t, res.Config)
	if cfg["pii"] == nil || cfg["listen"] != ":8080" {
		t.Error("base settings were dropped")
	}
	providers := cfg["providers"].([]any)
	if len(providers) != 2 {
		t.Fatalf("providers: %v", providers)
	}
	p := providers[1].(map[string]any)
	if p["name"] != "inference-llama" || p["local"] != true || p["base_url"] != "http://x:8000" {
		t.Errorf("provider %v", p)
	}
	targets := cfg["models"].(map[string]any)["chat-default"].([]any)
	if len(targets) != 2 || targets[0].(map[string]any)["provider"] != "inference-llama" || targets[1].(map[string]any)["provider"] != "openai" {
		t.Errorf("chat-default should try the pool, then openai: %v", targets)
	}
	if _, ok := cfg["models"].(map[string]any)["chat-hosted"]; !ok {
		t.Error("base alias lost")
	}
}

func TestOlderRouteKeepsAContestedAlias(t *testing.T) {
	newer := route("b/new", "2026-11-20T00:00:00Z", "chat-default")
	older := route("a/old", "2026-11-01T00:00:00Z", "chat-default", "chat-code")
	res, err := Merge([]byte(base), []Route{newer, older}) // input order must not matter
	if err != nil {
		t.Fatal(err)
	}
	if !res.Outcomes["a/old"].Applied {
		t.Error("the older route should win")
	}
	o := res.Outcomes["b/new"]
	if o.Applied || o.Reason != "AliasTaken" || !strings.Contains(o.Message, "a/old") {
		t.Errorf("newer route: %+v", o)
	}
	if strings.Contains(string(res.Config), "b-new") {
		t.Error("a rejected route must not leave a provider behind")
	}
}

func TestRejections(t *testing.T) {
	cases := map[string]Route{
		"AliasInBaseConfig":       route("ns/a", "1", "chat-hosted"),
		"ProviderNameTaken":       func() Route { r := route("ns/a", "1", "x"); r.Provider = "openai"; return r }(),
		"UnknownFallbackProvider": func() Route { r := route("ns/a", "1", "x"); r.Fallback[0].Provider = "azure"; return r }(),
	}
	for reason, r := range cases {
		res, err := Merge([]byte(base), []Route{r})
		if err != nil {
			t.Fatal(err)
		}
		if o := res.Outcomes["ns/a"]; o.Applied || o.Reason != reason {
			t.Errorf("%s: got %+v", reason, o)
		}
	}
}

func TestHashIsStableAndTracksChanges(t *testing.T) {
	r := []Route{route("ns/a", "1", "x"), route("ns/b", "2", "y")}
	one, _ := Merge([]byte(base), r)
	two, _ := Merge([]byte(base), []Route{r[1], r[0]})
	if one.Hash != two.Hash || string(one.Config) != string(two.Config) {
		t.Error("same routes in another order produced a different config")
	}
	r[0].TimeoutSeconds = 60
	three, _ := Merge([]byte(base), r)
	if three.Hash == one.Hash {
		t.Error("a changed route kept the same hash, so the gateway would not reload")
	}
}

func TestBadBaseConfig(t *testing.T) {
	if _, err := Merge([]byte("{not json"), nil); err == nil {
		t.Fatal("want an error")
	}
	res, err := Merge([]byte(`{}`), []Route{{Key: "ns/a", Provider: "p", Aliases: []string{"x"}}})
	if err != nil || !res.Outcomes["ns/a"].Applied {
		t.Fatalf("an empty base config should accept routes: %v %+v", err, res.Outcomes)
	}
}
