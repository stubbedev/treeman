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
		         WHEN TABLESPACE_NAME LIKE '\_tmbs\_%' THEN 'branch durables'
		         WHEN TABLESPACE_NAME LIKE '\_tmrs\_%' THEN 'restore stages'
		         ELSE 'snapshot templates'
		       END AS kind,
		       COUNT(DISTINCT SUBSTRING_INDEX(TABLESPACE_NAME, '/', 1)),
		       COUNT(*),
		       COALESCE(SUM(GREATEST(TOTAL_EXTENTS * EXTENT_SIZE, INITIAL_SIZE)), 0)
		FROM information_schema.FILES
		WHERE TABLESPACE_NAME LIKE '\_tm\_%/%' OR TABLESPACE_NAME LIKE '\_tmbs\_%/%' OR TABLESPACE_NAME LIKE '\_tmrs\_%/%'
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

const (
	dictionaryTableLimit   = 100_000
	dictionaryPoolMultiple = 8
)

type Dictionary struct {
	BaseTables      int64
	OwnedTables     int64
	FileBytes       int64
	BufferPoolBytes int64
}

func (d *Driver) Dictionary(ctx context.Context) (Dictionary, error) {
	var s Dictionary
	if err := d.DB.QueryRowContext(ctx, `
		SELECT COUNT(*),
		       COALESCE(SUM(TABLE_SCHEMA LIKE '\_tm\_%' OR TABLE_SCHEMA LIKE '\_tmbs\_%'), 0),
		       (SELECT TOTAL_EXTENTS * EXTENT_SIZE FROM information_schema.FILES WHERE TABLESPACE_NAME = 'mysql'),
		       @@GLOBAL.innodb_buffer_pool_size
		FROM information_schema.TABLES
		WHERE TABLE_TYPE = 'BASE TABLE'`).Scan(&s.BaseTables, &s.OwnedTables, &s.FileBytes, &s.BufferPoolBytes); err != nil {
		return Dictionary{}, fmt.Errorf("measure the data dictionary of %s: %w", d.Addr(), err)
	}
	return s, nil
}

func (s Dictionary) Strained() bool {
	return s.BaseTables > dictionaryTableLimit || s.FileBytes > dictionaryPoolMultiple*s.BufferPoolBytes
}

func (s Dictionary) String() string {
	return fmt.Sprintf("%d base table(s), %d of them in treeman's _tm_/_tmbs_ schemas; "+
		"mysql.ibd %.1f MiB against a %.1f MiB innodb_buffer_pool_size",
		s.BaseTables, s.OwnedTables, float64(s.FileBytes)/(1<<20), float64(s.BufferPoolBytes)/(1<<20))
}

func StrainedDictionaries(ctx context.Context, conns []config.MysqlConn) ([]string, error) {
	servers, err := ConnectServers(ctx, conns)
	errs := []error{err}
	var out []string
	for _, drv := range servers {
		s, err := drv.Dictionary(ctx)
		_ = drv.Close()
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if s.Strained() {
			out = append(out, fmt.Sprintf("mysql %s: %s", drv.Addr(), s))
		}
	}
	return out, errors.Join(errs...)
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
