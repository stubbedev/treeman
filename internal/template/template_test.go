package template

import (
	"errors"
	"testing"

	"github.com/stubbedev/treeman/internal/slug"
)

func ctx() Context {
	return FromSlug(slug.Slug{Value: "proj_1234", Source: slug.SourceTicket}, slug.DefaultRedisDBRange())
}

func TestRendersKnownKeys(t *testing.T) {
	c := ctx()
	got, err := Render("myapp_testing_{slug}", c)
	if err != nil {
		t.Fatal(err)
	}
	if got != "myapp_testing_proj_1234" {
		t.Errorf("got %q", got)
	}
	got, err = Render("phpunit-{slug_dash}-", c)
	if err != nil {
		t.Fatal(err)
	}
	if got != "phpunit-proj-1234-" {
		t.Errorf("got %q", got)
	}
}

func TestUnknownKeyErrors(t *testing.T) {
	_, err := Render("{nope}", ctx())
	if err == nil {
		t.Fatal("want error")
	}
	var re *RenderError
	if !errors.As(err, &re) || re.Key != "nope" || re.Hint != "" {
		t.Errorf("wrong error: %v", err)
	}
}

func TestNTokenRequiredWhenUsed(t *testing.T) {
	if _, err := Render("test_{n}", ctx()); err == nil {
		t.Errorf("want error when {n} used without WithN")
	}
	c := ctx().WithN(3)
	got, err := Render("test_{n}", c)
	if err != nil {
		t.Fatal(err)
	}
	if got != "test_3" {
		t.Errorf("got %q", got)
	}
}

func TestNameTokenRendersTheStoreName(t *testing.T) {
	_, err := Render("{name}_test_{n}", ctx().WithN(1))
	var re *RenderError
	if !errors.As(err, &re) || re.Key != "name" {
		t.Errorf("{name} without WithName: want an unknown-key error, got %v", err)
	}
	got, err := Render("{name}_test_{n}", ctx().WithName("app_testing_proj_1234").WithN(2))
	if err != nil {
		t.Fatal(err)
	}
	if got != "app_testing_proj_1234_test_2" {
		t.Errorf("got %q", got)
	}
}

func TestValidateNameFollowsTheScope(t *testing.T) {
	if err := Validate("{name}_test_{n}", Scope{N: true}); err == nil {
		t.Error("{name} outside Scope.Name: want an error")
	}
	if err := Validate("{name}_test_{n}", Scope{N: true, Name: true}); err != nil {
		t.Errorf("{name} with Scope.Name: %v", err)
	}
}

func TestPortTokensRenderFromMap(t *testing.T) {
	c := ctx().WithPorts(map[string]uint16{"octane": 8042, "webpack": 3042})
	got, err := Render("http://app.test:{port.octane}/assets:{port.webpack}", c)
	if err != nil {
		t.Fatal(err)
	}
	if got != "http://app.test:8042/assets:3042" {
		t.Errorf("got %q", got)
	}
}

func TestPortTokenUnknownSlotListsTheDeclaredSlots(t *testing.T) {
	c := ctx().WithPorts(map[string]uint16{"vite": 5173, "octane": 8042})
	_, err := Render("{port.typo}", c)
	var re *RenderError
	if !errors.As(err, &re) || re.Key != "port.typo" || re.Hint != "declared ports: slots: octane, vite" {
		t.Errorf("wrong error: %v", err)
	}
	_, err = Render("{port.octane}", ctx())
	if !errors.As(err, &re) || re.Hint != "no ports: slots are declared" {
		t.Errorf("no ports: wrong error: %v", err)
	}
}

func TestRenderMapResolvesAndFailsLoudly(t *testing.T) {
	vals := map[string]string{"failed": "2", "total": "7", "sep": " | "}
	got, err := RenderMap("{failed}{sep}{total}", vals)
	if err != nil {
		t.Fatal(err)
	}
	if got != "2 | 7" {
		t.Errorf("got %q", got)
	}
	// A key absent from the map is an unknown-key error, mirroring
	// Render — a typo in a status format must not render as empty.
	_, err = RenderMap("{failed}/{totl}", vals)
	var re *RenderError
	if !errors.As(err, &re) || re.Key != "totl" {
		t.Errorf("wrong error: %v", err)
	}
}

func TestValidatePorts(t *testing.T) {
	if err := Validate("{port.octane}", Scope{Refs: &Refs{Ports: []string{"octane"}}}); err != nil {
		t.Errorf("want valid, got %v", err)
	}
	if err := Validate("{port.unlisted}", Scope{Refs: &Refs{Ports: []string{"octane"}}}); err == nil {
		t.Errorf("want error for unlisted port slot")
	}
	if err := Validate("{port.anything}", Scope{}); err == nil {
		t.Errorf("want error when scope disallows port tokens")
	}
}

func storesCtx() Context {
	return ctx().WithStores(map[string]StoreRef{
		"app":  {Name: "app_x", Server: &Server{Host: "127.0.0.1", Port: 33061}},
		"file": {Name: "/tmp/app.sqlite"},
	})
}

func TestStoreTokensRenderByID(t *testing.T) {
	got, err := Render("{store.app.host}:{store.app.port}/{store.app.name} {store.file.name}", storesCtx())
	if err != nil {
		t.Fatal(err)
	}
	if got != "127.0.0.1:33061/app_x /tmp/app.sqlite" {
		t.Errorf("got %q", got)
	}
}

func TestStoreTokenErrorsNameTheChoices(t *testing.T) {
	for tmpl, hint := range map[string]string{
		"{store.nope.name}": "declared stores: app, file",
		"{store.app}":       "a store's fields are name, host, port",
		"{store.app.user}":  "a store's fields are name, host, port",
		"{store.file.host}": `store "file" is not served at a host and port`,
		"{store.file.port}": `store "file" is not served at a host and port`,
	} {
		var re *RenderError
		if _, err := Render(tmpl, storesCtx()); !errors.As(err, &re) || re.Hint != hint {
			t.Errorf("Render(%q) = %v, want hint %q", tmpl, err, hint)
		}
	}
	var re *RenderError
	if _, err := Render("{store.app.name}", ctx()); !errors.As(err, &re) || re.Hint != "no stores are declared" {
		t.Errorf("no stores: wrong error: %v", err)
	}
}

func TestValidateStoresFollowTheScope(t *testing.T) {
	sc := Scope{Refs: &Refs{Stores: map[string]bool{"app": true, "cache": false}}}
	for _, tmpl := range []string{"{store.app.name}", "{store.app.host}", "{store.app.port}", "{store.cache.name}"} {
		if err := Validate(tmpl, sc); err != nil {
			t.Errorf("Validate(%q): %v", tmpl, err)
		}
	}
	for _, tmpl := range []string{"{store.cache.host}", "{store.cache.port}", "{store.other.name}"} {
		if err := Validate(tmpl, sc); err == nil {
			t.Errorf("Validate(%q): want an error", tmpl)
		}
	}
	var re *RenderError
	if err := Validate("{store.app.name}", Scope{}); !errors.As(err, &re) || re.Hint != "not valid in this field" {
		t.Errorf("store token in a field without refs: got %v", err)
	}
	if err := Validate("{port.web}", Scope{N: true}); !errors.As(err, &re) || re.Hint != "not valid in this field" {
		t.Errorf("port token in a field without refs: got %v", err)
	}
}

func TestServerTokensNeedWithServer(t *testing.T) {
	got, err := Render("{host}:{port}/{name}", ctx().WithServer(Server{Host: "10.0.0.5", Port: 3307}).WithName("app_x"))
	if err != nil {
		t.Fatal(err)
	}
	if got != "10.0.0.5:3307/app_x" {
		t.Errorf("got %q", got)
	}
	for _, tmpl := range []string{"{host}", "{port}"} {
		if _, err := Render(tmpl, ctx()); err == nil {
			t.Errorf("want error when %s used without WithServer", tmpl)
		}
	}
	if err := Validate("{host}:{port}", Scope{Server: true}); err != nil {
		t.Errorf("want valid, got %v", err)
	}
	if err := Validate("{port}", Scope{Name: true}); err == nil {
		t.Errorf("want error when scope disallows server tokens")
	}
}

func TestRemovedKeysNameTheirReplacement(t *testing.T) {
	sc := Scope{Name: true, Server: true, Refs: &Refs{Ports: []string{"octane"}, Stores: map[string]bool{"app": true, "cache": false}}}
	for tmpl, hint := range map[string]string{
		"{db:0}":        "replaced by {store.app.name}",
		"{db:1}":        "replaced by {store.cache.name}",
		"{db_host:0}":   "replaced by {store.app.host}",
		"{db_port:0}":   "replaced by {store.app.port}",
		"{db:7}":        "replaced by {store.<id>.name}",
		"{db:x}":        "replaced by {store.<id>.name}",
		"{port_octane}": "replaced by {port.octane}",
		"{target_db}":   "replaced by {name}",
		"{target_host}": "replaced by {host}",
		"{target_port}": "replaced by {port}",
	} {
		var re *RenderError
		if err := Validate(tmpl, sc); !errors.As(err, &re) || re.Hint != hint {
			t.Errorf("Validate(%q) = %v, want hint %q", tmpl, err, hint)
		}
	}
}

func TestRedisTokensRenderInsideEachContextsWindow(t *testing.T) {
	sl := slug.Slug{Value: "proj_1234", Source: slug.SourceTicket}
	low, err := slug.NewRedisDBRange(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	high, err := slug.NewRedisDBRange(15, 15)
	if err != nil {
		t.Fatal(err)
	}
	repoA, repoB := FromSlug(sl, low), FromSlug(sl, high)
	for range 2 {
		for _, tc := range []struct {
			ctx  Context
			want string
		}{{repoA, "0/0"}, {repoB, "15/15"}} {
			got, err := Render("{slug_redis_queue}/{slug_redis_cache}", tc.ctx)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		}
	}
}
