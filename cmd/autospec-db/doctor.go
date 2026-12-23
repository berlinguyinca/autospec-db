package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	autospecdb "github.com/berlinguyinca/autospec-db"
	"github.com/berlinguyinca/autospec-db/internal/config"
	"github.com/berlinguyinca/autospec-db/internal/db"
	"github.com/berlinguyinca/autospec-db/internal/migrate"
	"github.com/berlinguyinca/autospec-db/internal/spool"
	"github.com/jackc/pgx/v5"
)

// doctorConn is the slice of *pgx.Conn doctor needs; tests substitute a fake.
type doctorConn interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Close(ctx context.Context) error
}

// probe is one established diagnostic connection plus its transport facts.
type probe struct {
	conn    doctorConn
	tls     bool
	version string
}

// Connection seams: real pgx by default, replaced in unit tests so doctor's
// verdict logic is testable without a database.
var (
	doctorConnectParams = func(ctx context.Context, p db.Params) (*probe, error) {
		c, err := db.Connect(ctx, p)
		if err != nil {
			return nil, err
		}
		return &probe{conn: c, tls: db.UsesTLS(c), version: db.ServerVersion(c)}, nil
	}
	doctorConnectDSN = func(ctx context.Context, dsn string, timeout time.Duration) (*probe, error) {
		c, err := db.ConnectDSN(ctx, dsn, timeout)
		if err != nil {
			return nil, err
		}
		return &probe{conn: c, tls: db.UsesTLS(c), version: db.ServerVersion(c)}, nil
	}
)

// plaintextAllowed reports the operator's explicit acknowledgement that
// credentials may travel unencrypted (AUTOSPEC_DB_ALLOW_PLAINTEXT, any
// non-empty value other than "0"). It turns a plaintext FAIL into a WARN.
func plaintextAllowed() bool {
	v := os.Getenv("AUTOSPEC_DB_ALLOW_PLAINTEXT")
	return v != "" && v != "0"
}

// report accumulates doctor's OK/WARN/FAIL lines and the final verdict.
type report struct {
	w      io.Writer
	checks int
	warns  int
	fails  int
}

func (r *report) line(tag, label, detail string) {
	fmt.Fprintf(r.w, "%-5s %-22s %s\n", tag, label, detail)
}
func (r *report) ok(label, detail string)   { r.checks++; r.line("OK", label, detail) }
func (r *report) warn(label, detail string) { r.checks++; r.warns++; r.line("WARN", label, detail) }
func (r *report) fail(label, detail string) { r.checks++; r.fails++; r.line("FAIL", label, detail) }
func (r *report) info(label, detail string) { r.line("", label, detail) }

// level routes a transport verdict to the matching severity.
func (r *report) level(l db.Level, label, detail string) {
	switch l {
	case db.LevelOK:
		r.ok(label, detail)
	case db.LevelWarn:
		r.warn(label, detail)
	default:
		r.fail(label, detail)
	}
}

// finish prints the summary and returns the exit code: 1 on any FAIL, 1 on
// any WARN when strict, else 0. "all checks OK" is printed only when there
// are neither failures nor warnings.
func (r *report) finish(strict bool) int {
	switch {
	case r.fails > 0:
		fmt.Fprintf(r.w, "autospec-db doctor: %d of %d checks FAILED, %d warning(s)\n", r.fails, r.checks, r.warns)
		return 1
	case r.warns > 0 && strict:
		fmt.Fprintf(r.w, "autospec-db doctor: %d warning(s) in %d checks (--strict: treated as failure)\n", r.warns, r.checks)
		return 1
	case r.warns > 0:
		fmt.Fprintf(r.w, "autospec-db doctor: %d warning(s) in %d checks — NOT all OK\n", r.warns, r.checks)
		return 0
	}
	fmt.Fprintf(r.w, "autospec-db doctor: all %d checks OK\n", r.checks)
	return 0
}

// tlsCheck turns a connection's transport into a real, counted check.
func (r *report) tlsCheck(label string, t db.Transport, tErr error, state db.TLSState) {
	if tErr != nil {
		r.fail(label, "cannot classify transport: "+tErr.Error())
		return
	}
	lvl, detail := db.TLSVerdict(t, state, plaintextAllowed())
	r.level(lvl, label, detail)
}

// cmdDoctor reports OK/WARN/FAIL diagnostics. Exit 1 if any check FAILs (or,
// with --strict, WARNs).
func cmdDoctor(args []string) int { return runDoctor(args, os.Stdout) }

func runDoctor(args []string, out io.Writer) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	strict := fs.Bool("strict", false, "exit non-zero on warnings as well as failures")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	r := &report{w: out}
	ok, fail, info := r.ok, r.fail, r.info

	// config files
	conf, confExists := config.LoadConf()
	if confExists {
		ok("db.conf", config.ConfPath())
	} else {
		fail("db.conf", "missing at "+config.ConfPath())
	}
	if _, err := os.Stat(config.EnvPath()); err == nil {
		ok("db.env", config.EnvPath())
	} else {
		fail("db.env", "missing at "+config.EnvPath())
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// admin connectivity + server facts + transport
	var adminConn doctorConn
	if confExists && conf.AdminPassword != "" {
		params := adminParams(conf, conf.Name, 8*time.Second)
		t, tErr := db.DescribeParams(params)
		p, err := doctorConnectParams(ctx, params)
		if err != nil {
			fail("admin connect", err.Error())
			r.tlsCheck("admin tls", t, tErr, db.TLSUnknown)
		} else {
			adminConn = p.conn
			defer adminConn.Close(context.Background())
			ok("admin connect", conf.AdminUser+"@"+conf.Host+":"+conf.Port+"/"+conf.Name)
			info("server version", p.version)
			r.tlsCheck("admin tls", t, tErr, db.StateOf(p.tls))
		}
	} else {
		fail("admin connect", "no usable admin credentials in db.conf")
	}

	// agent DSNs: connectivity AND transport — the emit DSN is the credential
	// every agent session actually uses, the read DSN is handed to dashboards.
	dsnCheck := func(name, role, envVar string, dsn string, present bool) {
		if !present {
			fail(name+" connect", "no "+envVar)
			return
		}
		t, tErr := db.DescribeDSN(dsn)
		p, err := doctorConnectDSN(ctx, dsn, 8*time.Second)
		if err != nil {
			fail(name+" connect", err.Error())
			r.tlsCheck(name+" tls", t, tErr, db.TLSUnknown)
			return
		}
		ok(name+" connect", role+" reachable")
		r.tlsCheck(name+" tls", t, tErr, db.StateOf(p.tls))
		p.conn.Close(context.Background())
	}
	emitDSN, emitPresent := config.EmitDSN()
	dsnCheck("emit", "autospec_emit", "AUTOSPEC_DB_DSN", emitDSN, emitPresent)
	readDSN, readPresent := config.ReadDSN()
	dsnCheck("read", "autospec_read", "AUTOSPEC_DB_READ_DSN", readDSN, readPresent)

	// migration status
	embedded, _ := migrate.Embedded(autospecdb.Migrations)
	if adminConn != nil {
		var pending []string
		for _, name := range embedded {
			var seen int
			err := adminConn.QueryRow(ctx,
				"select 1 from autospec.schema_migrations where filename = $1", name).Scan(&seen)
			if err != nil || seen != 1 {
				pending = append(pending, name)
			}
		}
		if len(pending) == 0 {
			ok("migrations", fmt.Sprintf("%d applied, 0 pending", len(embedded)))
		} else {
			fail("migrations", fmt.Sprintf("pending: %v", pending))
		}
	} else {
		info("migrations", fmt.Sprintf("%d embedded (server unreachable)", len(embedded)))
	}

	// spool
	sp := spool.Default(config.SpoolPath())
	size, lines, _ := sp.Stat()
	info("spool", fmt.Sprintf("%s: %d bytes, %d line(s)", sp.Path(), size, lines))

	return r.finish(*strict)
}
