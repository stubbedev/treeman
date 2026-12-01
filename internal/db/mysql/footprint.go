package mysql

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"

	"github.com/stubbedev/treeman/internal/config"
)

type Footprint struct {
	Kind    string
	Schemas int
	Tables  int
	Bytes   int64
}

func (d *Driver) Footprint(ctx context.Context) ([]Footprint, error) {
	rows, err := d.DB.QueryContext(ctx, `
		SELECT CASE
		         WHEN NAME LIKE '\_tmbs\_%' THEN 'branch durables'
		         WHEN NAME LIKE '\_tmrs\_%' THEN 'restore stages'
		         ELSE 'snapshot templates'
		       END AS kind,
		       COUNT(DISTINCT SUBSTRING_INDEX(NAME, '/', 1)),
		       COUNT(*),
		       COALESCE(SUM(ALLOCATED_SIZE), 0)
		FROM information_schema.INNODB_TABLESPACES
		WHERE NAME LIKE '\_tm\_%/%' OR NAME LIKE '\_tmbs\_%/%' OR NAME LIKE '\_tmrs\_%/%'
		GROUP BY kind
		ORDER BY kind`)
	if err != nil {
		return nil, fmt.Errorf("measure the schemas treeman owns on %s: %w", d.Addr(), err)
	}
	defer func() { _ = rows.Close() }()
	var out []Footprint
	for rows.Next() {
		var f Footprint
		if err := rows.Scan(&f.Kind, &f.Schemas, &f.Tables, &f.Bytes); err != nil {
			return nil, fmt.Errorf("measure the schemas treeman owns on %s: %w", d.Addr(), err)
		}
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("measure the schemas treeman owns on %s: %w", d.Addr(), err)
	}
	return out, nil
}

func (d *Driver) Addr() string {
	host, port := d.Endpoint()
	if port == 0 {
		return host
	}
	return net.JoinHostPort(host, strconv.Itoa(int(port)))
}

func ConnectServers(ctx context.Context, conns []config.MysqlConn) ([]*Driver, error) {
	seen := make(map[string]bool, len(conns))
	var out []*Driver
	var errs []error
	for _, c := range conns {
		drv, err := Connect(ctx, c)
		if err != nil {
			errs = append(errs, fmt.Errorf("connect mysql %s: %w", c.Host, err))
			continue
		}
		if seen[drv.Addr()] {
			_ = drv.Close()
			continue
		}
		seen[drv.Addr()] = true
		out = append(out, drv)
	}
	return out, errors.Join(errs...)
}
