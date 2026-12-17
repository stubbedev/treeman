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
	if !errors.As(err, &re) || re.UnknownKey != "nope" {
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
	if !errors.As(err, &re) || re.UnknownKey != "name" {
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
	if err := Validate("{name}_test_{n}", Scope{AllowN: true}); err == nil {
		t.Error("{name} outside AllowName: want an error")
	}
	if err := Validate("{name}_test_{n}", Scope{AllowN: true, AllowName: true}); err != nil {
		t.Errorf("{name} with AllowName: %v", err)
	}
}

func TestPortTokensRenderFromMap(t *testing.T) {
	c := ctx().WithPorts(map[string]uint16{"octane": 8042, "webpack": 3042})
	got, err := Render("http://app.test:{port_octane}/assets:{port_webpack}", c)
	if err != nil {
		t.Fatal(err)
	}
	if got != "http://app.test:8042/assets:3042" {
		t.Errorf("got %q", got)
	}
}

func TestPortTokenUnknownSlotErrors(t *testing.T) {
	c := ctx().WithPorts(map[string]uint16{"octane": 8042})
	_, err := Render("{port_typo}", c)
	if err == nil {
		t.Fatal("want error for unknown port slot")
	}
	var re *RenderError
	if !errors.As(err, &re) || re.UnknownKey != "port_typo" {
		t.Errorf("wrong error: %v", err)
	}
}

func TestPortTokenWithoutAnyPortsErrors(t *testing.T) {
	if _, err := Render("{port_octane}", ctx()); err == nil {
		t.Fatal("want error when ports map empty")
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
	if !errors.As(err, &re) || re.UnknownKey != "totl" {
		t.Errorf("wrong error: %v", err)
	}
}

func TestValidateAllowedPorts(t *testing.T) {
	if err := Validate("{port_octane}", Scope{AllowedPorts: []string{"octane"}}); err != nil {
		t.Errorf("want valid, got %v", err)
	}
	if err := Validate("{port_unlisted}", Scope{AllowedPorts: []string{"octane"}}); err == nil {
		t.Errorf("want error for unlisted port slot")
	}
	if err := Validate("{port_anything}", Scope{}); err == nil {
		t.Errorf("want error when scope disallows port tokens")
	}
}

func TestDBTokensRenderByIndex(t *testing.T) {
	c := ctx().WithDBs([]DB{{Name: "app_proj_1234"}, {Name: "mongodb_testing"}})
	got, err := Render("{db:0}/{db:1}", c)
	if err != nil {
		t.Fatal(err)
	}
	if got != "app_proj_1234/mongodb_testing" {
		t.Errorf("got %q", got)
	}
	for _, tmpl := range []string{"{db:2}", "{db:-1}", "{db:+1}", "{db: 1}", "{db:}", "{db:x}"} {
		var re *RenderError
		if _, err := Render(tmpl, c); !errors.As(err, &re) || re.UnknownKey == "" {
			t.Errorf("Render(%q): want unknown-key error, got %v", tmpl, err)
		}
	}
	if _, err := Render("{db:0}", ctx()); err == nil {
		t.Errorf("want error when {db:0} used without WithDBs")
	}
}

func TestValidateDBCount(t *testing.T) {
	if err := Validate("{db:1}", Scope{DBCount: 2}); err != nil {
		t.Errorf("want valid, got %v", err)
	}
	if err := Validate("{db:2}", Scope{DBCount: 2}); err == nil {
		t.Errorf("want error for an index past the declared databases")
	}
	if err := Validate("{db:0}", Scope{}); err == nil {
		t.Errorf("want error when scope disallows db tokens")
	}
}

func TestDBServerTokensRenderTheServerOfANetworkDatabase(t *testing.T) {
	c := ctx().WithDBs([]DB{{Name: "app_x", Server: &Server{Host: "127.0.0.1", Port: 33061}}, {Name: "/tmp/app.sqlite"}})
	got, err := Render("{db_host:0}:{db_port:0}/{db:0}", c)
	if err != nil {
		t.Fatal(err)
	}
	if got != "127.0.0.1:33061/app_x" {
		t.Errorf("got %q", got)
	}
	for _, tmpl := range []string{"{db_host:1}", "{db_port:1}", "{db_host:2}", "{db_port:x}"} {
		var re *RenderError
		if _, err := Render(tmpl, c); !errors.As(err, &re) || re.UnknownKey == "" {
			t.Errorf("Render(%q): want unknown-key error, got %v", tmpl, err)
		}
	}
}

func TestTargetServerTokensNeedWithTargetServer(t *testing.T) {
	got, err := Render("{target_host}:{target_port}", ctx().WithTargetServer(Server{Host: "10.0.0.5", Port: 3307}))
	if err != nil {
		t.Fatal(err)
	}
	if got != "10.0.0.5:3307" {
		t.Errorf("got %q", got)
	}
	if _, err := Render("{target_host}", ctx()); err == nil {
		t.Errorf("want error when {target_host} used without WithTargetServer")
	}
}

func TestValidateServerTokensFollowTheScope(t *testing.T) {
	if err := Validate("{db_host:0}", Scope{DBCount: 2, DBServers: []bool{true, false}}); err != nil {
		t.Errorf("want valid, got %v", err)
	}
	if err := Validate("{db_port:1}", Scope{DBCount: 2, DBServers: []bool{true, false}}); err == nil {
		t.Errorf("want error for a database without a server")
	}
	if err := Validate("{target_port}", Scope{AllowTargetServer: true}); err != nil {
		t.Errorf("want valid, got %v", err)
	}
	if err := Validate("{target_port}", Scope{AllowTargetDB: true}); err == nil {
		t.Errorf("want error when scope disallows target server tokens")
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
