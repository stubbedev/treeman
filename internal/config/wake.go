package config

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/template"
)

// WakeConfig declares how a portless service is woken by an external
// event instead of a connection to a public port.
type WakeConfig struct {
	// Redis wakes the service from Redis keyspace activity on a
	// matching key.
	Redis *RedisWake `yaml:"redis,omitempty"`
}

// RedisWake watches a Redis database for writes to keys matching Keys
// and starts its service on each event.
type RedisWake struct {
	// Connection names a `connections.redis` block; omitted uses the
	// singular `connections.redis` block.
	Connection string `yaml:"connection,omitempty"`

	// DB is a template for the logical database index to watch. It
	// renders to an integer inside the connection's `db_min`..`db_max`
	// window.
	DB string `yaml:"db"`

	// Keys is a non-empty Redis glob pattern in pattern syntax, matched
	// against keys in DB. Values are templates using the slug family.
	Keys string `yaml:"keys"`
}

// RedisWakeTarget is a Redis wake declaration resolved for one
// worktree.
type RedisWakeTarget struct {
	Conn *RedisConn
	DB   int
	Keys string
}

// ResolveRedisWake resolves the Redis connection of w and renders its
// db and keys templates for slugValue.
func (c *Config) ResolveRedisWake(w RedisWake, slugValue string) (RedisWakeTarget, error) {
	conn, window, err := c.wakeRedisConn(w.Connection)
	if err != nil {
		return RedisWakeTarget{}, fmt.Errorf("wake.redis.connection: %w", err)
	}
	db, err := renderWakeDB(w.DB, window, slugValue)
	if err != nil {
		return RedisWakeTarget{}, fmt.Errorf("wake.redis.db: %w", err)
	}
	keys, err := renderWakeKeys(w.Keys, window, slugValue)
	if err != nil {
		return RedisWakeTarget{}, fmt.Errorf("wake.redis.keys: %w", err)
	}
	return RedisWakeTarget{Conn: conn, DB: db, Keys: keys}, nil
}

func (c *Config) wakeRedisConn(name string) (*RedisConn, slug.RedisDBRange, error) {
	conn, err := c.Connections.ResolveRedis(name)
	if err != nil {
		return nil, slug.DefaultRedisDBRange(), err
	}
	if conn == nil {
		return nil, slug.DefaultRedisDBRange(), errors.New(
			"no redis connection is configured; declare connections.redis or name a connections.redis block with connection: <name>",
		)
	}
	window, err := conn.DBRange()
	if err != nil {
		return nil, slug.DefaultRedisDBRange(), err
	}
	return conn, window, nil
}

func renderWakeDB(tmpl string, window slug.RedisDBRange, slugValue string) (int, error) {
	rendered, err := template.Render(tmpl, template.FromSlug(slug.Slug{Value: slugValue}, window))
	if err != nil {
		return 0, err
	}
	db, err := strconv.Atoi(rendered)
	if err != nil {
		return 0, fmt.Errorf("db %q must render to an integer, got %q", tmpl, rendered)
	}
	lo, hi := window.Bounds()
	if db < lo || db > hi {
		return 0, fmt.Errorf("db renders to %d, outside the redis db window %d..%d", db, lo, hi)
	}
	return db, nil
}

func renderWakeKeys(tmpl string, window slug.RedisDBRange, slugValue string) (string, error) {
	keys, err := template.Render(tmpl, template.FromSlug(slug.Slug{Value: slugValue}, window))
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(keys) == "" {
		return "", errors.New("keys must not render empty")
	}
	return keys, nil
}

func (c *Config) validateRedisWake(path string, rw RedisWake) []error {
	var errs []error
	_, window, connErr := c.wakeRedisConn(rw.Connection)
	if connErr != nil {
		errs = append(errs, fmt.Errorf("%s.connection: %w", path, connErr))
	}
	if strings.TrimSpace(rw.DB) == "" {
		errs = append(errs, fmt.Errorf("%s.db: db is required", path))
	} else if _, err := renderWakeDB(rw.DB, window, "x"); err != nil {
		errs = append(errs, fmt.Errorf("%s.db: %w", path, err))
	}
	if strings.TrimSpace(rw.Keys) == "" {
		errs = append(errs, fmt.Errorf("%s.keys: keys is required", path))
	} else if _, err := renderWakeKeys(rw.Keys, window, "x"); err != nil {
		errs = append(errs, fmt.Errorf("%s.keys: %w", path, err))
	}
	return errs
}

func (c *Config) validateServiceWake(path string, svc ServiceConfig) []error {
	if svc.Wake == nil {
		return nil
	}
	var errs []error
	if svc.Port != "" {
		errs = append(errs, fmt.Errorf("%s: wake is only allowed on a service without a port", path))
	}
	if svc.Wake.Redis == nil {
		errs = append(errs, fmt.Errorf("%s.redis: a wake mechanism is required", path))
		return errs
	}
	return append(errs, c.validateRedisWake(path+".redis", *svc.Wake.Redis)...)
}
