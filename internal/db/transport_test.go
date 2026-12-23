package db

import (
	"strings"
	"testing"
)

func TestIsLocalHost(t *testing.T) {
	cases := map[string]bool{
		"":                      true,
		"localhost":             true,
		"LOCALHOST":             true,
		"localhost.":            true,
		"db.localhost":          true,
		"127.0.0.1":             true,
		"127.8.9.10":            true,
		"::1":                   true,
		"[::1]":                 true,
		"/var/run/postgresql":   true,
		"@abstract":             true,
		"db.example.com":        false,
		"10.0.0.5":              false,
		"192.168.1.10":          false,
		"0.0.0.0":               false,
		"fe80::1%eth0":          false,
		"localhost.example.com": false,
		"notlocalhost":          false,
	}
	for host, want := range cases {
		if got := IsLocalHost(host); got != want {
			t.Errorf("IsLocalHost(%q) = %v, want %v", host, got, want)
		}
	}
}

func TestDescribeDSN(t *testing.T) {
	// Keep the PG* environment from leaking into the classification.
	for _, k := range []string{"PGHOST", "PGSSLMODE", "PGSSLROOTCERT", "PGSERVICE", "PGPORT"} {
		t.Setenv(k, "")
	}
	cases := []struct {
		name      string
		dsn       string
		wantMode  string
		wantHosts []string
		wantLocal bool
	}{
		{"url prefer", "postgresql://u:p@db.example.com:6432/a?sslmode=prefer&connect_timeout=2", "prefer", []string{"db.example.com"}, false},
		{"url default is prefer", "postgresql://u:p@db.example.com:5432/a", "prefer", []string{"db.example.com"}, false},
		{"url disable", "postgresql://u:p@db.example.com/a?sslmode=disable", "disable", []string{"db.example.com"}, false},
		{"url allow", "postgresql://u:p@db.example.com/a?sslmode=allow", "allow", []string{"db.example.com"}, false},
		{"url require", "postgresql://u:p@db.example.com/a?sslmode=require", "require", []string{"db.example.com"}, false},
		{"url verify-full", "postgresql://u:p@db.example.com/a?sslmode=verify-full", "verify-full", []string{"db.example.com"}, false},
		{"keyword prefer", "host=10.1.2.3 port=5432 user=u password=p dbname=a sslmode=prefer", "prefer", []string{"10.1.2.3"}, false},
		{"keyword require", "host=10.1.2.3 user=u password='p w' dbname=a sslmode=require", "require", []string{"10.1.2.3"}, false},
		{"loopback prefer", "postgresql://u:p@127.0.0.1:5432/a?sslmode=prefer", "prefer", []string{"127.0.0.1"}, true},
		{"localhost disable", "postgresql://u:p@localhost/a?sslmode=disable", "disable", []string{"localhost"}, true},
		{"unix socket", "host=/var/run/postgresql user=u dbname=a sslmode=prefer", "disable", []string{"/var/run/postgresql"}, true},
		{"multi host mixed", "postgresql://u:p@localhost:5432,db.example.com:5432/a?sslmode=prefer", "prefer", []string{"localhost", "db.example.com"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := DescribeDSN(tc.dsn)
			if err != nil {
				t.Fatalf("DescribeDSN: %v", err)
			}
			if got.SSLMode != tc.wantMode {
				t.Errorf("SSLMode = %q, want %q", got.SSLMode, tc.wantMode)
			}
			if strings.Join(got.Hosts, ",") != strings.Join(tc.wantHosts, ",") {
				t.Errorf("Hosts = %v, want %v", got.Hosts, tc.wantHosts)
			}
			if got.Local() != tc.wantLocal {
				t.Errorf("Local() = %v, want %v", got.Local(), tc.wantLocal)
			}
		})
	}
	if _, err := DescribeDSN("postgresql://u:p@db.example.com/a?sslmode=bogus"); err == nil {
		t.Error("DescribeDSN accepted an invalid sslmode")
	}
}

func TestDescribeParamsDefaultsToPrefer(t *testing.T) {
	t.Setenv("PGSSLMODE", "")
	got, err := DescribeParams(Params{Host: "db.example.com", Port: "6432", User: "u", Password: "p' \\q", Database: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if got.SSLMode != "prefer" || got.Local() {
		t.Errorf("got %+v, want remote prefer", got)
	}
}

func TestTLSVerdict(t *testing.T) {
	remote := func(mode string) Transport { return Transport{Hosts: []string{"db.example.com"}, SSLMode: mode} }
	local := func(mode string) Transport { return Transport{Hosts: []string{"127.0.0.1"}, SSLMode: mode} }
	sock := Transport{Hosts: []string{"/var/run/postgresql"}, SSLMode: "disable"}

	cases := []struct {
		name    string
		t       Transport
		state   TLSState
		allow   bool
		want    Level
		contain string
	}{
		// The reported bug: prefer silently downgraded on a network host.
		{"remote prefer plaintext", remote("prefer"), TLSOff, false, LevelFail, "silently fell back to plaintext"},
		{"remote prefer plaintext acknowledged", remote("prefer"), TLSOff, true, LevelWarn, "AUTOSPEC_DB_ALLOW_PLAINTEXT"},
		{"remote disable plaintext", remote("disable"), TLSOff, false, LevelWarn, "explicitly configured"},
		{"remote allow plaintext", remote("allow"), TLSOff, false, LevelWarn, "explicitly configured"},
		{"remote disable unreachable", remote("disable"), TLSUnknown, false, LevelWarn, "explicitly configured"},
		{"remote prefer with tls", remote("prefer"), TLSOn, false, LevelWarn, "permits a silent downgrade"},
		{"remote allow with tls", remote("allow"), TLSOn, false, LevelWarn, "permits a silent downgrade"},
		{"remote prefer unreachable", remote("prefer"), TLSUnknown, false, LevelWarn, "permits plaintext"},
		{"remote require with tls", remote("require"), TLSOn, false, LevelOK, "certificate not verified"},
		{"remote require unreachable", remote("require"), TLSUnknown, false, LevelOK, "enforced"},
		{"remote verify-ca", remote("verify-ca"), TLSOn, false, LevelOK, "sslmode=verify-ca"},
		{"remote verify-full", remote("verify-full"), TLSOn, false, LevelOK, "sslmode=verify-full"},
		// The acknowledgement never upgrades anything to OK or hides a weak mode.
		{"ack does not bless prefer+tls", remote("prefer"), TLSOn, true, LevelWarn, "permits a silent downgrade"},
		// Loopback / unix socket: no network exposure whatever the mode.
		{"loopback prefer plaintext", local("prefer"), TLSOff, false, LevelOK, "loopback/unix socket"},
		{"loopback disable plaintext", local("disable"), TLSOff, false, LevelOK, "loopback/unix socket"},
		{"loopback with tls", local("require"), TLSOn, false, LevelOK, "in use"},
		{"unix socket", sock, TLSOff, false, LevelOK, "loopback/unix socket"},
		{"mixed hosts count as remote", Transport{Hosts: []string{"localhost", "db.example.com"}, SSLMode: "prefer"}, TLSOff, false, LevelFail, "plaintext"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, detail := TLSVerdict(tc.t, tc.state, tc.allow)
			if got != tc.want {
				t.Errorf("level = %v, want %v (detail: %s)", got, tc.want, detail)
			}
			if !strings.Contains(detail, tc.contain) {
				t.Errorf("detail %q does not contain %q", detail, tc.contain)
			}
		})
	}
}
