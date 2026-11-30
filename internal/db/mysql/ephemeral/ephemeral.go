// Package ephemeral runs private, throwaway mysqld containers on
// datadirs treeman owns: one builds a template datadir per migration
// fingerprint, and one serves a worktree's test databases from a
// reflink copy of that template while the shared server catches up.
// Nothing in them is durable: a crash means rebuilding, so they run
// without fsync, doublewrite or a binlog.
package ephemeral

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/stubbedev/treeman/internal/fsclone"
	"github.com/stubbedev/treeman/internal/store"
)

// Label marks every container this package starts, so a sweep can
// find the ones a crashed daemon left behind.
const Label = "dev.stubbe.treeman.ephemeral"

const internalPort = "3306/tcp"

// socket is where the private mysqld listens locally and where the
// in-container client looks for it, inside the datadir: the one
// directory the server always owns.
const socket = "/var/lib/mysql/mysqld.sock"

// serverBase makes mysqld ignore the image's option files and names
// everything it relies on, so the private server behaves the same on
// every image and host, including ones where it cannot read them.
// --no-defaults must come first.
var serverBase = []string{
	"--no-defaults",
	"--datadir=/var/lib/mysql",
	"--socket=" + socket,
	"--pid-file=/var/lib/mysql/mysqld.pid",
	"--secure-file-priv=NULL",
}

var noDurability = []string{
	"--disable-log-bin",
	"--performance-schema=OFF",
	"--innodb-flush-method=nosync",
	"--innodb-doublewrite=OFF",
	"--innodb-flush-log-at-trx-commit=0",
	"--innodb-buffer-pool-size=134217728",
	"--innodb-redo-log-capacity=67108864",
	"--skip-mysqlx",
}

// Root is the directory holding every template and server datadir,
// next to the treeman store so TREEMAN_DB_PATH isolates it too.
func Root() (string, error) {
	dbPath, err := store.DefaultDBPath()
	if err != nil {
		return "", fmt.Errorf("resolve the treeman data directory: %w", err)
	}
	return filepath.Join(filepath.Dir(dbPath), "mysql-ephemeral"), nil
}

// TemplateDir is the template datadir of a migration fingerprint.
func TemplateDir(fingerprint string) (string, error) {
	root, err := Root()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "templates", fingerprint), nil
}

// RemoveTemplate deletes the template datadir of fingerprint, if any.
func RemoveTemplate(fingerprint string) error {
	dir, err := TemplateDir(fingerprint)
	if err != nil {
		return err
	}
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("remove the ephemeral template datadir %s: %w", dir, err)
	}
	return nil
}

// CopyDatadir copies the datadir src to dst, reflinked where the
// filesystem allows. As root it also keeps every file's owner: mysqld
// started as root drops to the image's own user, which must still own
// the copy.
func CopyDatadir(ctx context.Context, src, dst string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return fmt.Errorf("read datadir %s: %w", src, err)
	}
	if _, _, err := fsclone.CopyTree(ctx, src, dst, info); err != nil {
		return fmt.Errorf("copy datadir %s to %s: %w", src, dst, err)
	}
	if os.Geteuid() != 0 {
		return nil
	}
	return filepath.WalkDir(src, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		uid, gid, err := owner(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if err := os.Lchown(filepath.Join(dst, rel), uid, gid); err != nil {
			return fmt.Errorf("keep the owner of %s in the datadir copy: %w", rel, err)
		}
		return nil
	})
}

// Spec is how to run a private mysqld that behaves like the shared one.
type Spec struct {
	EngineBin string
	Image     string
	Settings  []string
}

// MirroredSettings reads the shared server's settings that change how
// DDL and data behave, as mysqld flags for a private server.
func MirroredSettings(ctx context.Context, db *sql.DB) ([]string, error) {
	var sqlMode, charset, collation, timeZone string
	var lowerCase, explicitTS, maxPacket int64
	if err := db.QueryRowContext(ctx, `SELECT @@GLOBAL.sql_mode, @@GLOBAL.character_set_server,
		@@GLOBAL.collation_server, @@GLOBAL.time_zone, @@GLOBAL.lower_case_table_names,
		@@GLOBAL.explicit_defaults_for_timestamp, @@GLOBAL.max_allowed_packet`).
		Scan(&sqlMode, &charset, &collation, &timeZone, &lowerCase, &explicitTS, &maxPacket); err != nil {
		return nil, fmt.Errorf("read the shared server's settings: %w", err)
	}
	flags := []string{
		"--sql-mode=" + sqlMode,
		"--character-set-server=" + charset,
		"--collation-server=" + collation,
		"--lower-case-table-names=" + strconv.FormatInt(lowerCase, 10),
		"--explicit-defaults-for-timestamp=" + strconv.FormatInt(explicitTS, 10),
		"--max-allowed-packet=" + strconv.FormatInt(maxPacket, 10),
	}
	if timeZone != "SYSTEM" {
		flags = append(flags, "--default-time-zone="+timeZone)
	}
	return flags, nil
}

var systemAccounts = map[string]bool{
	"mysql.sys": true, "mysql.session": true, "mysql.infoschema": true,
}

// AccountStatements returns the CREATE USER and GRANT statements of
// every account on the shared server except MySQL's own and
// root@localhost, which a fresh datadir already has. The statements
// carry each account's stored authentication hash, never a password.
func AccountStatements(ctx context.Context, db *sql.DB) ([]string, error) {
	accounts, err := copiedAccounts(ctx, db)
	if err != nil {
		return nil, err
	}
	var stmts []string
	for _, a := range accounts {
		who := quoteString(a.user) + "@" + quoteString(a.host)
		var create string
		if err := db.QueryRowContext(ctx, "SHOW CREATE USER "+who).Scan(&create); err != nil {
			return nil, fmt.Errorf("read the definition of account %s: %w", who, err)
		}
		stmts = append(stmts, create)
		grants, err := showGrants(ctx, db, who)
		if err != nil {
			return nil, err
		}
		stmts = append(stmts, grants...)
	}
	return stmts, nil
}

type account struct{ user, host string }

func copiedAccounts(ctx context.Context, db *sql.DB) ([]account, error) {
	rows, err := db.QueryContext(ctx, `SELECT user, host FROM mysql.user ORDER BY user, host`)
	if err != nil {
		return nil, fmt.Errorf("list the shared server's accounts: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var accounts []account
	for rows.Next() {
		var a account
		if err := rows.Scan(&a.user, &a.host); err != nil {
			return nil, fmt.Errorf("read an account of the shared server: %w", err)
		}
		if systemAccounts[a.user] || a.user == "" || (a.user == "root" && a.host == "localhost") {
			continue
		}
		accounts = append(accounts, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the shared server's accounts: %w", err)
	}
	return accounts, nil
}

func showGrants(ctx context.Context, db *sql.DB, who string) ([]string, error) {
	rows, err := db.QueryContext(ctx, "SHOW GRANTS FOR "+who)
	if err != nil {
		return nil, fmt.Errorf("read the grants of account %s: %w", who, err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var g string
		if err := rows.Scan(&g); err != nil {
			return nil, fmt.Errorf("read a grant of account %s: %w", who, err)
		}
		out = append(out, g)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the grants of account %s: %w", who, err)
	}
	return out, nil
}

func quoteString(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(s) + "'"
}

// Initialize creates a fresh datadir at dir, owned by the user mysqld
// runs as (see serverUser).
func Initialize(ctx context.Context, spec Spec, dir string) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("create datadir %s: %w", dir, err)
	}
	uid, gid := serverUser()
	if err := os.Chown(dir, uid, gid); err != nil {
		return fmt.Errorf("hand datadir %s to uid %d: %w", dir, uid, err)
	}
	args := append([]string{
		"run", "--rm", "--entrypoint", "mysqld", "--user", userFlag(uid, gid),
		"-v", dir + ":/var/lib/mysql", spec.Image,
	}, append(append(slices.Clone(serverBase), "--initialize-insecure"), spec.Settings...)...)
	if out, err := run(ctx, spec.EngineBin, args...); err != nil {
		return fmt.Errorf("initialize a mysqld datadir at %s with %s: %w: %s", dir, spec.Image, err, out)
	}
	return nil
}

// Server is a running private mysqld.
type Server struct {
	EngineBin string
	Container string
	Host      string
	Port      uint16
	Datadir   string
}

// Start runs a private mysqld named name on datadir, published on a
// free loopback port, and waits until it accepts queries.
func Start(ctx context.Context, spec Spec, name, datadir string, labels map[string]string) (Server, error) {
	args := []string{
		"run", "-d", "--name", name, "--entrypoint", "mysqld", "--user", userFlag(serverUser()),
		"-v", datadir + ":/var/lib/mysql", "-p", "127.0.0.1::3306", "--label", Label + "=1",
	}
	for k, v := range labels {
		args = append(args, "--label", k+"="+v)
	}
	args = append(append(append(append(args, spec.Image), serverBase...), spec.Settings...), noDurability...)
	srv := Server{EngineBin: spec.EngineBin, Container: name, Datadir: datadir}
	if out, err := run(ctx, spec.EngineBin, args...); err != nil {
		return srv, fmt.Errorf("start mysqld container %s on %s: %w: %s", name, datadir, err, out)
	}
	if err := srv.awaitReady(ctx); err != nil {
		return srv, err
	}
	host, port, err := srv.publishedAddr(ctx)
	if err != nil {
		return srv, err
	}
	srv.Host, srv.Port = host, port
	return srv, nil
}

const readyTimeout = 2 * time.Minute

func (s Server) awaitReady(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	logs := func() string {
		out, _ := run(context.WithoutCancel(ctx), s.EngineBin, "logs", "--tail", "20", s.Container)
		return out
	}
	for {
		if _, err := run(ctx, s.EngineBin, "exec", s.Container, "mysql", "--socket="+socket, "-uroot", "-e", "SELECT 1"); err == nil {
			return nil
		}
		if ctx.Err() == nil && !s.Running(ctx) {
			return fmt.Errorf("mysqld container %s exited before accepting queries: %s", s.Container, logs())
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for mysqld container %s to accept queries: %w: %s", s.Container, ctx.Err(), logs())
		case <-tick.C:
		}
	}
}

// Running reports whether the container exists and runs.
func (s Server) Running(ctx context.Context) bool {
	out, err := run(ctx, s.EngineBin, "inspect", "-f", "{{.State.Running}}", s.Container)
	return err == nil && out == "true"
}

func (s Server) publishedAddr(ctx context.Context) (string, uint16, error) {
	out, err := run(ctx, s.EngineBin, "port", s.Container, internalPort)
	if err != nil {
		return "", 0, fmt.Errorf("read the published port of %s: %w: %s", s.Container, err, out)
	}
	first, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	host, portStr, err := net.SplitHostPort(first)
	if err != nil {
		return "", 0, fmt.Errorf("parse the published address %q of %s: %w", first, s.Container, err)
	}
	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil {
		return "", 0, fmt.Errorf("parse the published port %q of %s: %w", portStr, s.Container, err)
	}
	return host, uint16(port), nil
}

// ExecRoot runs SQL as root over the container's local socket.
func (s Server) ExecRoot(ctx context.Context, sqlText string) error {
	cmd := exec.CommandContext(ctx, s.EngineBin, "exec", "-i", s.Container, "mysql", "--socket="+socket, "-uroot")
	cmd.Stdin = strings.NewReader(sqlText)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("run SQL as root in %s: %w: %s", s.Container, err, bytes.TrimSpace(out))
	}
	return nil
}

const shutdownTimeoutSeconds = "300"

// Shutdown stops mysqld cleanly, so its datadir can be copied and
// booted again, and removes the container.
func (s Server) Shutdown(ctx context.Context) error {
	if out, err := run(ctx, s.EngineBin, "stop", "-t", shutdownTimeoutSeconds, s.Container); err != nil {
		return fmt.Errorf("stop mysqld container %s: %w: %s", s.Container, err, out)
	}
	if out, err := run(ctx, s.EngineBin, "rm", s.Container); err != nil {
		return fmt.Errorf("remove mysqld container %s: %w: %s", s.Container, err, out)
	}
	return nil
}

// Remove kills the container and deletes its datadir. Both being gone
// already is not an error.
func Remove(ctx context.Context, engineBin, container, datadir string) error {
	var errs []error
	if out, err := run(ctx, engineBin, "rm", "-f", container); err != nil && !strings.Contains(out, "No such container") {
		errs = append(errs, fmt.Errorf("remove mysqld container %s: %w: %s", container, err, out))
	}
	if err := os.RemoveAll(datadir); err != nil {
		errs = append(errs, fmt.Errorf("remove datadir %s: %w", datadir, err))
	}
	return errors.Join(errs...)
}

// ServerPrefix starts the name of every container that serves a
// worktree; template builds use BuildPrefix instead.
const (
	ServerPrefix = "treeman-mysql-"
	BuildPrefix  = "treeman-mysql-build-"
)

// Containers lists the names of every container this package started,
// running or not.
func Containers(ctx context.Context, engineBin string) ([]string, error) {
	out, err := run(ctx, engineBin, "ps", "-a", "--filter", "label="+Label, "--format", "{{.Names}}")
	if err != nil {
		return nil, fmt.Errorf("list ephemeral mysqld containers with %s: %w: %s", engineBin, err, out)
	}
	if out == "" {
		return nil, nil
	}
	return strings.Split(out, "\n"), nil
}

// Idle reports whether no client but the caller is connected.
func Idle(ctx context.Context, db *sql.DB) (bool, error) {
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.PROCESSLIST
		WHERE ID <> CONNECTION_ID() AND COMMAND NOT IN ('Daemon', 'Binlog Dump')
		AND USER NOT IN ('event_scheduler', 'system user')`).Scan(&n); err != nil {
		return false, fmt.Errorf("count the clients of the ephemeral server: %w", err)
	}
	return n == 0, nil
}

// unprivilegedID owns the datadirs and runs mysqld when treeman runs
// as root: mysqld refuses uid 0, and handing it the datadir on the host
// spares it a chown inside the container, which a container without
// CAP_CHOWN cannot do.
const unprivilegedID = 65532

// serverUser is the uid:gid mysqld runs as: this process's own, so the
// datadirs stay its own, or unprivilegedID under root.
func serverUser() (uid, gid int) {
	if os.Geteuid() == 0 {
		return unprivilegedID, unprivilegedID
	}
	return os.Getuid(), os.Getgid()
}

func userFlag(uid, gid int) string {
	return strconv.Itoa(uid) + ":" + strconv.Itoa(gid)
}

func run(ctx context.Context, bin string, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, bin, args...).CombinedOutput()
	return string(bytes.TrimSpace(out)), err
}
