package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/stubbedev/treeman/internal/db/ident"
	"github.com/stubbedev/treeman/internal/db/restorestage"
)

type clonePlan struct {
	tables []plannedTable
}

type plannedTable struct {
	name    string
	create  string
	cols    []string
	hasRows bool
}

func (p clonePlan) createScript() string {
	var b strings.Builder
	for _, t := range p.tables {
		b.WriteString(t.create)
		b.WriteString(";\n")
	}
	return b.String()
}

func (p clonePlan) tableNames() []string {
	names := make([]string, len(p.tables))
	for i, t := range p.tables {
		names[i] = t.name
	}
	return names
}

func (p clonePlan) populated() []plannedTable {
	var out []plannedTable
	for _, t := range p.tables {
		if t.hasRows && len(t.cols) > 0 {
			out = append(out, t)
		}
	}
	return out
}

const rowProbeBatch = 256

func (d *Driver) planClone(ctx context.Context, source string) (clonePlan, error) {
	qsource, err := ident.QuoteMySQL(source)
	if err != nil {
		return clonePlan{}, err
	}
	tables, _, err := d.listTablesAndViews(ctx, source)
	if err != nil {
		return clonePlan{}, fmt.Errorf("list the tables of %s: %w", qsource, err)
	}
	if len(tables) == 0 {
		return clonePlan{}, nil
	}
	conn, release, err := sessionConn(ctx, d.DB)
	if err != nil {
		return clonePlan{}, err
	}
	defer release()
	names := make([]string, len(tables))
	for i, t := range tables {
		names[i] = t.name
	}
	creates, err := showCreateTables(ctx, conn, qsource, names)
	if err != nil {
		return clonePlan{}, err
	}
	cols, err := nonGeneratedColumnsBySchema(ctx, conn, source)
	if err != nil {
		return clonePlan{}, fmt.Errorf("list the columns of %s: %w", qsource, err)
	}
	populated, err := populatedTables(ctx, conn, qsource, names)
	if err != nil {
		return clonePlan{}, err
	}
	plan := clonePlan{tables: make([]plannedTable, len(names))}
	for i, n := range names {
		plan.tables[i] = plannedTable{name: n, create: creates[i], cols: cols[n], hasRows: populated[i]}
	}
	return plan, nil
}

func showCreateTables(ctx context.Context, conn *sql.Conn, qsource string, names []string) ([]string, error) {
	var script strings.Builder
	for _, n := range names {
		qn, err := ident.QuoteMySQL(n)
		if err != nil {
			return nil, err
		}
		script.WriteString("SHOW CREATE TABLE " + qsource + "." + qn + ";\n")
	}
	rows, err := conn.QueryContext(ctx, script.String())
	if err != nil {
		return nil, fmt.Errorf("SHOW CREATE TABLE for the %d tables of %s: %w", len(names), qsource, err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]string, 0, len(names))
	for i := range names {
		if i > 0 && !rows.NextResultSet() {
			return nil, fmt.Errorf("SHOW CREATE TABLE for the tables of %s: %d results, want %d: %w",
				qsource, i, len(names), errors.Join(rows.Err(), errors.New("result set missing")))
		}
		if !rows.Next() {
			return nil, fmt.Errorf("SHOW CREATE TABLE %s.%s: empty result: %w", qsource, names[i], errors.Join(rows.Err(), sql.ErrNoRows))
		}
		var gotName, create string
		if err := rows.Scan(&gotName, &create); err != nil {
			return nil, fmt.Errorf("SHOW CREATE TABLE %s.%s: %w", qsource, names[i], err)
		}
		out = append(out, create)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("SHOW CREATE TABLE for the tables of %s: %w", qsource, err)
	}
	return out, nil
}

func populatedTables(ctx context.Context, conn *sql.Conn, qsource string, names []string) ([]bool, error) {
	out := make([]bool, len(names))
	for lo := 0; lo < len(names); lo += rowProbeBatch {
		hi := min(lo+rowProbeBatch, len(names))
		var q strings.Builder
		for i := lo; i < hi; i++ {
			qn, err := ident.QuoteMySQL(names[i])
			if err != nil {
				return nil, err
			}
			if i > lo {
				q.WriteString(" UNION ALL ")
			}
			q.WriteString("SELECT " + strconv.Itoa(i) + ", EXISTS(SELECT 1 FROM " + qsource + "." + qn + ")")
		}
		if err := scanPopulated(ctx, conn, q.String(), out); err != nil {
			return nil, fmt.Errorf("probe which tables of %s hold rows: %w", qsource, err)
		}
	}
	return out, nil
}

func scanPopulated(ctx context.Context, conn *sql.Conn, query string, out []bool) error {
	rows, err := conn.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var i int
		var has bool
		if err := rows.Scan(&i, &has); err != nil {
			return err
		}
		out[i] = has
	}
	return rows.Err()
}

func (d *Driver) templatePlan(ctx context.Context, template string) (clonePlan, error) {
	d.plansMu.Lock()
	if d.plans == nil {
		d.plans = make(map[string]*sharedOnce[clonePlan])
	}
	p := d.plans[template]
	if p == nil {
		p = &sharedOnce[clonePlan]{}
		d.plans[template] = p
	}
	d.plansMu.Unlock()
	return p.do(ctx, func(ctx context.Context) (clonePlan, error) { return d.planClone(ctx, template) })
}

func (d *Driver) forgetPlan(schema string) {
	d.plansMu.Lock()
	delete(d.plans, schema)
	d.plansMu.Unlock()
}

func (d *Driver) buildFromPlan(ctx context.Context, plan clonePlan, source, dest string) error {
	if err := d.createPlannedTables(ctx, plan, dest); err != nil {
		return err
	}
	populated := plan.populated()
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(max(min(mysqlCloneFanout, len(populated)), 1))
	for _, t := range populated {
		g.Go(func() error { return copyOneTableData(gctx, d.DB, source, dest, t.name, t.cols) })
	}
	return g.Wait()
}

func (d *Driver) createPlannedTables(ctx context.Context, plan clonePlan, dest string) error {
	if len(plan.tables) == 0 {
		return nil
	}
	qdest, err := ident.QuoteMySQL(dest)
	if err != nil {
		return err
	}
	conn, release, err := sessionConn(ctx, d.DB)
	if err != nil {
		return err
	}
	defer release()
	if err := applyCloneSession(ctx, conn); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "USE "+qdest+";\n"+plan.createScript()); err != nil {
		return fmt.Errorf("create the %d tables of %s: %w", len(plan.tables), qdest, err)
	}
	return nil
}

func (d *Driver) createSchema(ctx context.Context, name string) (created bool, err error) {
	qn, err := ident.QuoteMySQL(name)
	if err != nil {
		return false, err
	}
	_, err = d.DB.ExecContext(ctx, "CREATE DATABASE "+qn+d.createCharsetClause())
	switch {
	case err == nil:
		return true, nil
	case hasErrorNumber(err, erDBCreateExists):
		return false, nil
	}
	return false, fmt.Errorf("CREATE DATABASE %s: %w", qn, err)
}

func (d *Driver) restoreFromPlan(ctx context.Context, plan clonePlan, template, target string) (err error) {
	if err := ident.ValidateMySQL(template); err != nil {
		return err
	}
	now := time.Now()
	d.reapStaleRestoreStages(ctx, now)
	created, err := d.createSchema(ctx, target)
	if err != nil {
		return fmt.Errorf("restore %s into %s: %w", template, target, err)
	}
	if !created {
		stage := restorestage.New(now)
		defer func() {
			if serr := d.drops.start(func(ctx context.Context) { d.dropRestoreStage(ctx, stage) }); serr != nil {
				err = errors.Join(err, fmt.Errorf("restore %s into %s: drop %s: %w", template, target, stage.Retired, serr))
			}
		}()
		if err := d.retireTables(ctx, stage, target); err != nil {
			return fmt.Errorf("restore %s into %s: %w", template, target, err)
		}
	}
	if err := d.buildFromPlan(ctx, plan, template, target); err != nil {
		return fmt.Errorf("restore %s into %s: %w", template, target, swapError(target, err))
	}
	if err := d.requireTables(ctx, target, plan.tableNames()); err != nil {
		return fmt.Errorf("restore %s into %s: %w", template, target, err)
	}
	if err := d.cloneDictionaryObjects(ctx, template, target); err != nil {
		return fmt.Errorf("restore %s into %s: %w", template, target, err)
	}
	return nil
}
