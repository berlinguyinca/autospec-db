package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/berlinguyinca/autospec-db/internal/config"
	"github.com/berlinguyinca/autospec-db/internal/db"
	"github.com/jackc/pgx/v5"
)

// fakeRow answers doctor's "select 1 from schema_migrations" probe.
type fakeRow struct{}

func (fakeRow) Scan(dest ...any) error {
	if p, ok := dest[0].(*int); ok {
		*p = 1
	}
	return nil
}

type fakeConn struct{}

func (fakeConn) QueryRow(context.Context, string, ...any) pgx.Row { return fakeRow{} }
func (fakeConn) Close(context.Context) error                      { return nil }

// doctorEnv builds an isolated ~/.autospec with the given host + sslmodes and
// replaces the connection seams with fakes reporting tlsInUse.
func doctorEnv(t *testing.T, host, confMode, dsnMode string, tlsInUse bool, connErr error) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, k := range []string{
		"AUTOSPEC_DB_CONF", "AUTOSPEC_DB_DSN", "AUTOSPEC_DB_READ_DSN", "AUTOSPEC_DB_ALLOW_PLAINTEXT",
		"DB_HOST", "DB_PORT", "DB_NAME", "DB_ADMIN_USER", "DB_ADMIN_PASSWORD", "DB_SSLMODE",
		"EMIT_PASSWORD", "READ_PASSWORD", "PGHOST", "PGPORT", "PGSSLMODE", "PGSSLROOTCERT", "PGSERVICE",
	} {
		t.Setenv(k, "")
	}
	dir := filepath.Join(home, ".autospec")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	conf := "DB_HOST=" + host + "\nDB_PORT=6432\nDB_NAME=autospec\nDB_ADMIN_USER=autospec\nDB_ADMIN_PASSWORD=adminpw\n"
	if confMode != "" {
		conf += "DB_SSLMODE=" + confMode + "\n"
	}
	if err := os.WriteFile(filepath.Join(dir, "db.conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	dsn := func(user string) string {
		return "postgresql://" + user + ":pw@" + host + ":6432/autospec?sslmode=" + dsnMode + "&connect_timeout=2"
	}
	env := "export AUTOSPEC_DB_DSN=\"" + dsn("autospec_emit") + "\"\n" +
		"export AUTOSPEC_DB_READ_DSN=\"" + dsn("autospec_read") + "\"\n"
	if err := os.WriteFile(filepath.Join(dir, "db.env"), []byte(env), 0o600); err != nil {
		t.Fatal(err)
	}

	origP, origD := doctorConnectParams, doctorConnectDSN
	t.Cleanup(func() { doctorConnectParams, doctorConnectDSN = origP, origD })
	mk := func() (*probe, error) {
		if connErr != nil {
			return nil, connErr
		}
		return &probe{conn: fakeConn{}, tls: tlsInUse, version: "17.6"}, nil
	}
	doctorConnectParams = func(context.Context, db.Params) (*probe, error) { return mk() }
	doctorConnectDSN = func(context.Context, string, time.Duration) (*probe, error) { return mk() }
}

func TestDoctorTransportVerdict(t *testing.T) {
	cases := []struct {
		name     string
		host     string
		confMode string // DB_SSLMODE in db.conf ("" = unset → prefer)
		dsnMode  string // sslmode in both db.env DSNs
		tls      bool
		allow    bool // AUTOSPEC_DB_ALLOW_PLAINTEXT=1
		args     []string
		wantExit int
		wantAll  bool     // "all N checks OK" printed
		want     []string // substrings that must appear
	}{
		{
			name: "issue repro: remote prefer, server refuses TLS",
			host: "db.example.com", confMode: "prefer", dsnMode: "prefer", tls: false,
			wantExit: 1,
			want: []string{
				"FAIL  admin tls", "FAIL  emit tls", "FAIL  read tls",
				"silently fell back to plaintext", "3 of 9 checks FAILED",
			},
		},
		{
			name: "unset DB_SSLMODE behaves like prefer",
			host: "db.example.com", confMode: "", dsnMode: "prefer", tls: false,
			wantExit: 1, want: []string{"FAIL  admin tls", "FAIL  emit tls", "FAIL  read tls"},
		},
		{
			name: "admin fixed but generated DSNs still plaintext",
			host: "10.20.30.40", confMode: "require", dsnMode: "prefer", tls: false,
			// (fake reports no TLS for every connection; the point is that the
			// emit/read DSNs are judged on their own)
			wantExit: 1, want: []string{"FAIL  emit tls", "FAIL  read tls"},
		},
		{
			name: "plaintext acknowledged via env: WARN, exit 0, not all OK",
			host: "db.example.com", confMode: "prefer", dsnMode: "prefer", tls: false, allow: true,
			wantExit: 0,
			want:     []string{"WARN  admin tls", "WARN  emit tls", "WARN  read tls", "3 warning(s) in 9 checks — NOT all OK"},
		},
		{
			name: "plaintext acknowledged but --strict: exit 1",
			host: "db.example.com", confMode: "prefer", dsnMode: "prefer", tls: false, allow: true,
			args: []string{"--strict"}, wantExit: 1,
			want: []string{"WARN  emit tls", "--strict"},
		},
		{
			name: "explicit sslmode=disable: WARN, exit 0, not all OK",
			host: "db.example.com", confMode: "disable", dsnMode: "disable", tls: false,
			wantExit: 0, want: []string{"WARN  admin tls", "WARN  emit tls", "explicitly configured", "NOT all OK"},
		},
		{
			name: "prefer that happened to negotiate TLS: WARN",
			host: "db.example.com", confMode: "prefer", dsnMode: "prefer", tls: true,
			wantExit: 0, want: []string{"WARN  emit tls", "permits a silent downgrade", "NOT all OK"},
		},
		{
			name: "require with TLS: all OK",
			host: "db.example.com", confMode: "require", dsnMode: "require", tls: true,
			wantExit: 0, wantAll: true,
			want: []string{"OK    admin tls", "OK    emit tls", "OK    read tls", "all 9 checks OK"},
		},
		{
			name: "require with TLS stays green under --strict",
			host: "db.example.com", confMode: "require", dsnMode: "verify-full", tls: true,
			args: []string{"--strict"}, wantExit: 0, wantAll: true,
		},
		{
			name: "loopback prefer without TLS is not exposure",
			host: "127.0.0.1", confMode: "prefer", dsnMode: "prefer", tls: false,
			wantExit: 0, wantAll: true, want: []string{"OK    emit tls", "loopback/unix socket"},
		},
		{
			name: "localhost disable without TLS is not exposure",
			host: "localhost", confMode: "disable", dsnMode: "disable", tls: false,
			args: []string{"--strict"}, wantExit: 0, wantAll: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doctorEnv(t, tc.host, tc.confMode, tc.dsnMode, tc.tls, nil)
			if tc.allow {
				t.Setenv("AUTOSPEC_DB_ALLOW_PLAINTEXT", "1")
			}
			var out bytes.Buffer
			code := runDoctor(tc.args, &out)
			got := out.String()
			if code != tc.wantExit {
				t.Errorf("exit = %d, want %d\n%s", code, tc.wantExit, got)
			}
			if hasAll := strings.Contains(got, "checks OK"); hasAll != tc.wantAll {
				t.Errorf("\"all checks OK\" printed = %v, want %v\n%s", hasAll, tc.wantAll, got)
			}
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("output missing %q\n%s", w, got)
				}
			}
			if strings.Contains(got, "adminpw") || strings.Contains(got, ":pw@") {
				t.Errorf("doctor output leaked a credential\n%s", got)
			}
		})
	}
}

// An unreachable server must still surface the weak sslmode of each DSN.
func TestDoctorUnreachableStillClassifiesTransport(t *testing.T) {
	doctorEnv(t, "db.example.com", "prefer", "prefer", false, errors.New("dial tcp: connection refused"))
	var out bytes.Buffer
	code := runDoctor(nil, &out)
	got := out.String()
	if code != 1 {
		t.Errorf("exit = %d, want 1\n%s", code, got)
	}
	for _, w := range []string{"FAIL  admin connect", "FAIL  emit connect", "WARN  emit tls", "WARN  read tls", "permits plaintext"} {
		if !strings.Contains(got, w) {
			t.Errorf("output missing %q\n%s", w, got)
		}
	}
}

func TestEffectiveSSLMode(t *testing.T) {
	cases := []struct {
		configured string
		requireTLS bool
		want       string
	}{
		{"", false, "prefer"}, // default unchanged
		{"prefer", false, "prefer"},
		{"disable", false, "disable"},
		{"require", false, "require"},
		{"", true, "require"},
		{"prefer", true, "require"},
		{"allow", true, "require"},
		{"disable", true, "require"},
		{"require", true, "require"},
		{"verify-ca", true, "verify-ca"},
		{"verify-full", true, "verify-full"},
	}
	for _, tc := range cases {
		if got := effectiveSSLMode(tc.configured, tc.requireTLS); got != tc.want {
			t.Errorf("effectiveSSLMode(%q, %v) = %q, want %q", tc.configured, tc.requireTLS, got, tc.want)
		}
	}
}

func TestInstallTransportWarning(t *testing.T) {
	tr := func(host, mode string) db.Transport { return db.Transport{Hosts: []string{host}, SSLMode: mode} }
	cases := []struct {
		name    string
		t       db.Transport
		state   db.TLSState
		warn    bool
		contain string
	}{
		{"remote prefer plaintext", tr("db.example.com", "prefer"), db.TLSOff, true, "PLAINTEXT right now"},
		{"remote prefer with tls", tr("db.example.com", "prefer"), db.TLSOn, true, "nothing enforces it"},
		{"remote disable", tr("db.example.com", "disable"), db.TLSOff, true, "sslmode=disable"},
		{"remote allow", tr("db.example.com", "allow"), db.TLSOff, true, "sslmode=allow"},
		{"remote require", tr("db.example.com", "require"), db.TLSOn, false, ""},
		{"remote verify-full", tr("db.example.com", "verify-full"), db.TLSOn, false, ""},
		{"loopback prefer", tr("127.0.0.1", "prefer"), db.TLSOff, false, ""},
		{"localhost disable", tr("localhost", "disable"), db.TLSOff, false, ""},
		{"unix socket", tr("/var/run/postgresql", "disable"), db.TLSOff, false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lines := transportWarning(tc.t, tc.state, "/h/.autospec/db.env")
			if (len(lines) > 0) != tc.warn {
				t.Fatalf("warned = %v, want %v: %v", len(lines) > 0, tc.warn, lines)
			}
			if !tc.warn {
				return
			}
			all := strings.Join(lines, "\n")
			for _, w := range []string{tc.contain, "AUTOSPEC_DB_DSN", "AUTOSPEC_DB_READ_DSN", "/h/.autospec/db.env", "--require-tls"} {
				if !strings.Contains(all, w) {
					t.Errorf("warning missing %q:\n%s", w, all)
				}
			}
			for _, l := range lines {
				if !strings.HasPrefix(l, "WARNING: ") {
					t.Errorf("line not prefixed WARNING: %q", l)
				}
			}
		})
	}
}

// buildDSN must carry the effective (possibly --require-tls) mode into the DSN.
func TestBuildDSNCarriesSSLMode(t *testing.T) {
	for _, mode := range []string{"prefer", "require"} {
		conf := doctorConf("db.example.com", mode)
		tr, err := db.DescribeDSN(buildDSN("autospec_emit", "s3cr/et", conf))
		if err != nil {
			t.Fatal(err)
		}
		if tr.SSLMode != mode {
			t.Errorf("generated DSN sslmode = %q, want %q", tr.SSLMode, mode)
		}
	}
}

func doctorConf(host, mode string) *config.Conf {
	return &config.Conf{Host: host, Port: "6432", Name: "autospec", SSLMode: mode}
}
