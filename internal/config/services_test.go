package config

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v4"
)

func TestServicesDecodeAndDefaults(t *testing.T) {
	dir := writeTmp(t, `
ports:
  web: [8000, 8099]
  assets: [3000, 3099]
stores:
  app:
    engine: mysql
    name: app_{slug}
services:
  web:
    run: php artisan serve --port=$PORT
    port: web
    idle: 5m
    ready: 30s
    stop: 2s
    cwd: app
    env:
      APP_URL: "http://localhost:{port.web}"
      DB: "{store.app.name}"
  assets:
    run: pnpm dev --port $PORT
    port: assets
    idle: never
  queue:
    run: php artisan queue:work
    with: web
`)
	cfg, err := LoadLayered(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]ServiceConfig{
		"web": {
			Run:   "php artisan serve --port=$PORT",
			Port:  "web",
			Idle:  IdleSetting{Duration: 5 * time.Minute},
			Ready: Duration(30 * time.Second),
			Stop:  Duration(2 * time.Second),
			Cwd:   "app",
			Env: map[string]string{
				"APP_URL": "http://localhost:{port.web}",
				"DB":      "{store.app.name}",
			},
		},
		"assets": {
			Run:   "pnpm dev --port $PORT",
			Port:  "assets",
			Idle:  IdleSetting{Never: true},
			Ready: Duration(DefaultServiceReady),
			Stop:  Duration(DefaultServiceStop),
		},
		"queue": {
			Run:   "php artisan queue:work",
			With:  "web",
			Idle:  IdleSetting{Duration: DefaultServiceIdle},
			Ready: Duration(DefaultServiceReady),
			Stop:  Duration(DefaultServiceStop),
		},
	}
	if !reflect.DeepEqual(cfg.Services, want) {
		t.Fatalf("services:\n got %+v\nwant %+v", cfg.Services, want)
	}
}

func TestServicesRejectBadIdle(t *testing.T) {
	for _, idle := range []string{"0s", "-1m", "ten minutes", "10"} {
		_, err := Parse([]byte("services:\n  web:\n    run: x\n    port: web\n    idle: "+idle+"\n"), "c.yaml")
		if err == nil || !strings.Contains(err.Error(), "idle (line 5)") {
			t.Errorf("idle: %s: err = %v; want an idle duration error on line 5", idle, err)
		}
	}
	_, err := Parse([]byte("services:\n  web:\n    run: x\n    port: web\n    idle: {every: 10m}\n"), "c.yaml")
	if err == nil || !strings.Contains(err.Error(), "idle (line 5): want a string") {
		t.Errorf("mapping idle: err = %v; want a scalar error on line 5", err)
	}
}

func TestServicesRejectBadDurations(t *testing.T) {
	for _, field := range []string{"ready", "stop"} {
		_, err := Parse([]byte("services:\n  web:\n    run: x\n    port: web\n    "+field+": soon\n"), "c.yaml")
		if err == nil || !strings.Contains(err.Error(), "duration (line 5)") {
			t.Errorf("%s: err = %v; want a duration error on line 5", field, err)
		}
	}
}

func TestServicesValidate(t *testing.T) {
	base := `
ports:
  web: [8000, 8099]
  assets: [3000, 3099]
  ws: [6000, 6099]
services:
  web:
    run: server --port=$PORT
    port: web
  assets:
    run: assets --port=$PORT
    port: assets
`
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{
			name: "neither port nor with",
			body: base + "  queue:\n    run: worker\n",
			want: "services.queue: needs port: <slot>, with: <service>, or both",
		},
		{
			name: "run required",
			body: base + "  queue:\n    port: web\n",
			want: "services.queue: run is required",
		},
		{
			name: "unknown port slot",
			body: base + "  worker:\n    run: worker\n    port: wbe\n",
			want: `services.worker: port "wbe" is not a declared ports: slot (declared: assets, web, ws)`,
		},
		{
			name: "slot used twice",
			body: base + "  dup:\n    run: dup\n    port: web\n",
			want: `services.web: port "web" is already used by services.dup`,
		},
		{
			name: "self with cycle",
			body: base + "  loop2:\n    run: x\n    with: loop2\n",
			want: `services.loop2: with forms a cycle through "loop2"`,
		},
		{
			name: "with cycle",
			body: base + "  a:\n    run: a\n    with: b\n  b:\n    run: b\n    with: a\n",
			want: `services.a: with forms a cycle through "a"`,
		},
		{
			name: "with unknown service",
			body: base + "  queue:\n    run: queue\n    with: nope\n",
			want: `services.queue: with names unknown service "nope"`,
		},
		{
			name: "with target has no port",
			body: base + "  queue:\n    run: queue\n    with: plain\n  plain:\n    run: plain\n    with: other\n  other:\n    run: other\n",
			want: `services.queue: with "plain" must name a service that has a port`,
		},
		{
			name: "with chain rooted at a port is valid",
			body: base + "  worker:\n    run: worker\n    with: assets\n  queue:\n    run: queue\n    with: worker\n",
			want: "",
		},
		{
			name: "with and port pre-warms",
			body: base + "  warm:\n    run: warm\n    port: ws\n  extra:\n    run: extra\n    with: warm\n",
			want: "",
		},
		{
			name: "bad id",
			body: base + "  Web:\n    run: web\n    port: assets\n",
			want: `services.Web: service id "Web" must match`,
		},
		{
			name: "id may use hyphen",
			body: base + "  asset-worker:\n    run: worker\n    with: web\n",
			want: "",
		},
		{
			name: "absolute cwd",
			body: base + "  worker:\n    run: worker\n    with: web\n    cwd: /tmp\n",
			want: `services.worker.cwd: "/tmp" must be a relative path inside the worktree`,
		},
		{
			name: "escaping cwd",
			body: base + "  worker:\n    run: worker\n    with: web\n    cwd: ../outside\n",
			want: `services.worker.cwd: "../outside" must stay inside the worktree`,
		},
		{
			name: "cwd inside is valid",
			body: base + "  worker:\n    run: worker\n    with: web\n    cwd: app/frontend\n",
			want: "",
		},
		{
			name: "env template unknown key",
			body: base + "  worker:\n    run: worker\n    with: web\n    env:\n      X: \"{slag}\"\n",
			want: "services.worker.env[X]: unknown template key {slag}",
		},
		{
			name: "env template old token",
			body: base + "  worker:\n    run: worker\n    with: web\n    env:\n      X: \"{port_web}\"\n",
			want: "services.worker.env[X]: unknown template key {port_web} (replaced by {port.web})",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Parse([]byte(tc.body), "c.yaml")
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			err = cfg.Validate()
			if tc.want == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %v should contain %q", err, tc.want)
			}
		})
	}
}

func TestServiceIdleSettingRoundTrips(t *testing.T) {
	cfg := Config{Services: map[string]ServiceConfig{
		"web": {
			Run:   "server --port=$PORT",
			Port:  "web",
			Idle:  IdleSetting{Duration: 5 * time.Minute},
			Ready: Duration(30 * time.Second),
			Stop:  Duration(2 * time.Second),
			Cwd:   "app",
			Env:   map[string]string{"X": "{slug}"},
		},
		"queue": {
			Run:   "worker",
			With:  "web",
			Idle:  IdleSetting{Never: true},
			Ready: Duration(DefaultServiceReady),
			Stop:  Duration(DefaultServiceStop),
		},
	}}
	body, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Parse(body, "roundtrip.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Services, cfg.Services) {
		t.Fatalf("round trip changed services:\n got %+v\nwant %+v", got.Services, cfg.Services)
	}
	if !strings.Contains(string(body), "idle: never") {
		t.Errorf("never did not marshal as `never`:\n%s", body)
	}
}

func TestServicesWakeDecodeAndRoundTrip(t *testing.T) {
	dir := writeTmp(t, `
connections:
  redis:
    default:
      url: redis://127.0.0.1:6379/0
      db_min: 0
      db_max: 3
ports:
  web: [8000, 8099]
services:
  web:
    run: server --port=$PORT
    port: web
  queue:
    run: worker
    with: web
    wake:
      redis:
        connection: default
        db: "{slug_redis_queue}"
        keys: "app-{slug}:queues:*"
`)
	cfg, err := LoadLayered(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := &WakeConfig{Redis: &RedisWake{
		Connection: "default",
		DB:         "{slug_redis_queue}",
		Keys:       "app-{slug}:queues:*",
	}}
	if !reflect.DeepEqual(cfg.Services["queue"].Wake, want) {
		t.Fatalf("queue wake = %+v, want %+v", cfg.Services["queue"].Wake, want)
	}
	round := Config{Services: map[string]ServiceConfig{
		"queue": {
			Run:   "worker",
			With:  "web",
			Idle:  IdleSetting{Duration: DefaultServiceIdle},
			Ready: Duration(DefaultServiceReady),
			Stop:  Duration(DefaultServiceStop),
			Wake:  want,
		},
	}}
	body, err := yaml.Marshal(round)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Parse(body, "roundtrip.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Services, round.Services) {
		t.Fatalf("round trip changed services:\n got %+v\nwant %+v", got.Services, round.Services)
	}
}

func TestServicesWakeValidate(t *testing.T) {
	base := `
ports:
  web: [8000, 8099]
connections:
  redis:
    url: redis://127.0.0.1:6379/0
services:
  web:
    run: server --port=$PORT
    port: web
`
	namedBase := `
ports:
  web: [8000, 8099]
connections:
  redis:
    cache:
      url: redis://127.0.0.1:6379/0
      db_min: 0
      db_max: 2
services:
  web:
    run: server --port=$PORT
    port: web
`
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{
			name: "valid default connection",
			body: base + `  queue:
    run: worker
    with: web
    wake:
      redis:
        db: "{slug_redis_queue}"
        keys: "app-{slug}:queues:*"
`,
			want: "",
		},
		{
			name: "busy on a wake follower",
			body: base + `  queue:
    run: worker
    with: web
    busy: worker status --busy
    wake:
      redis:
        db: "{slug_redis_queue}"
        keys: "app-{slug}:queues:*"
`,
			want: "",
		},
		{
			name: "busy on a follower that never idles",
			body: base + `  queue:
    run: worker
    with: web
    busy: worker status --busy
`,
			want: "services.queue.busy: " + ErrBusyWithoutIdleStop.Error(),
		},
		{
			name: "valid named connection with db window",
			body: namedBase + `  queue:
    run: worker
    with: web
    wake:
      redis:
        connection: cache
        db: "{slug_redis_cache}"
        keys: "app-{slug}:queues:*"
`,
			want: "",
		},
		{
			name: "wake on a ported service",
			body: base + `  worker:
    run: worker
    port: web
    wake:
      redis:
        db: "{slug_redis_queue}"
        keys: "app-{slug}:*"
`,
			want: "services.worker.wake: wake is only allowed on a service without a port",
		},
		{
			name: "wake without redis",
			body: base + `  queue:
    run: worker
    with: web
    wake: {}
`,
			want: "services.queue.wake.redis: a wake mechanism is required",
		},
		{
			name: "no redis connection",
			body: `
ports:
  web: [8000, 8099]
services:
  web:
    run: server --port=$PORT
    port: web
  queue:
    run: worker
    with: web
    wake:
      redis:
        db: "6"
        keys: "app-{slug}:*"
`,
			want: "services.queue.wake.redis.connection: no redis connection is configured",
		},
		{
			name: "unknown named connection",
			body: namedBase + `  queue:
    run: worker
    with: web
    wake:
      redis:
        connection: nope
        db: "1"
        keys: "app-{slug}:*"
`,
			want: `services.queue.wake.redis.connection: connections.redis: no connection named "nope"`,
		},
		{
			name: "db outside window",
			body: base + `  queue:
    run: worker
    with: web
    wake:
      redis:
        db: "16"
        keys: "app-{slug}:*"
`,
			want: "services.queue.wake.redis.db: db renders to 16, outside the redis db window 6..15",
		},
		{
			name: "db outside named window",
			body: namedBase + `  queue:
    run: worker
    with: web
    wake:
      redis:
        connection: cache
        db: "3"
        keys: "app-{slug}:*"
`,
			want: "services.queue.wake.redis.db: db renders to 3, outside the redis db window 0..2",
		},
		{
			name: "db not an integer",
			body: base + `  queue:
    run: worker
    with: web
    wake:
      redis:
        db: "nope"
        keys: "app-{slug}:*"
`,
			want: `services.queue.wake.redis.db: db "nope" must render to an integer`,
		},
		{
			name: "db empty",
			body: base + `  queue:
    run: worker
    with: web
    wake:
      redis:
        db: ""
        keys: "app-{slug}:*"
`,
			want: "services.queue.wake.redis.db: db is required",
		},
		{
			name: "db unknown template key",
			body: base + `  queue:
    run: worker
    with: web
    wake:
      redis:
        db: "{port.web}"
        keys: "app-{slug}:*"
`,
			want: "services.queue.wake.redis.db: unknown template key {port.web}",
		},
		{
			name: "keys empty",
			body: base + `  queue:
    run: worker
    with: web
    wake:
      redis:
        db: "6"
        keys: ""
`,
			want: "services.queue.wake.redis.keys: keys is required",
		},
		{
			name: "keys unknown template key",
			body: base + `  queue:
    run: worker
    with: web
    wake:
      redis:
        db: "6"
        keys: "app-{slag}:*"
`,
			want: "services.queue.wake.redis.keys: unknown template key {slag}",
		},
		{
			name: "keys port token rejected",
			body: base + `  queue:
    run: worker
    with: web
    wake:
      redis:
        db: "6"
        keys: "app-{port.web}:*"
`,
			want: "services.queue.wake.redis.keys: unknown template key {port.web}",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Parse([]byte(tc.body), "c.yaml")
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			err = cfg.Validate()
			if tc.want == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %v should contain %q", err, tc.want)
			}
		})
	}
}
