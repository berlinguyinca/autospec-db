package db

import (
	"fmt"
	"net"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// Transport describes how a connection string reaches its server: which hosts
// it may dial and which sslmode governs the wire. It is derived from the same
// pgconn parse that the real connection uses, so URL DSNs, keyword strings and
// the PG* environment fallbacks are all classified exactly as they will behave.
type Transport struct {
	Hosts   []string
	SSLMode string // disable | allow | prefer | require | verify-ca | verify-full
}

// TLSState is what a live connection actually negotiated.
type TLSState int

const (
	TLSUnknown TLSState = iota // no connection was established
	TLSOn
	TLSOff
)

// StateOf converts a UsesTLS result into a TLSState.
func StateOf(usesTLS bool) TLSState {
	if usesTLS {
		return TLSOn
	}
	return TLSOff
}

// Level is the severity of a transport verdict.
type Level int

const (
	LevelOK Level = iota
	LevelWarn
	LevelFail
)

func (l Level) String() string {
	switch l {
	case LevelOK:
		return "OK"
	case LevelWarn:
		return "WARN"
	default:
		return "FAIL"
	}
}

// IsLocalHost reports whether host never leaves this machine: a unix-socket
// path, "localhost", or a loopback IP. An empty host is libpq's local default.
func IsLocalHost(host string) bool {
	h := strings.TrimSpace(host)
	if h == "" || strings.HasPrefix(h, "/") || strings.HasPrefix(h, "@") {
		return true
	}
	h = strings.TrimSuffix(strings.TrimPrefix(h, "["), "]")
	if i := strings.IndexByte(h, '%'); i >= 0 { // IPv6 zone
		h = h[:i]
	}
	if l := strings.ToLower(strings.TrimSuffix(h, ".")); l == "localhost" || strings.HasSuffix(l, ".localhost") {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// Local reports whether every host the connection may dial is local, i.e. no
// credential can cross a network regardless of sslmode.
func (t Transport) Local() bool {
	for _, h := range t.Hosts {
		if !IsLocalHost(h) {
			return false
		}
	}
	return true
}

// EnforcesTLS reports whether the sslmode refuses to fall back to plaintext.
func (t Transport) EnforcesTLS() bool {
	switch t.SSLMode {
	case "require", "verify-ca", "verify-full":
		return true
	}
	return false
}

// VerifiesServer reports whether the sslmode authenticates the server
// certificate (protection against an active man-in-the-middle).
func (t Transport) VerifiesServer() bool {
	return t.SSLMode == "verify-ca" || t.SSLMode == "verify-full"
}

// DescribeDSN classifies a DSN URL or keyword string without connecting.
func DescribeDSN(dsn string) (Transport, error) {
	cfg, err := pgconn.ParseConfig(dsn)
	if err != nil {
		return Transport{}, err
	}
	return describeConfig(cfg), nil
}

// DescribeParams classifies discrete Params without connecting.
func DescribeParams(p Params) (Transport, error) {
	return DescribeDSN(p.conninfo())
}

// describeConfig recovers hosts + effective sslmode from a parsed pgconn
// config. pgconn expands sslmode into an ordered attempt list per host:
// disable→[plain], allow→[plain,tls], prefer→[tls,plain], require+→[tls];
// the first attempt is the primary and the rest are Fallbacks.
func describeConfig(cfg *pgconn.Config) Transport {
	t := Transport{Hosts: []string{cfg.Host}}
	seen := map[string]bool{cfg.Host: true}
	for _, fb := range cfg.Fallbacks {
		if !seen[fb.Host] {
			seen[fb.Host] = true
			t.Hosts = append(t.Hosts, fb.Host)
		}
	}
	// Second attempt against the primary host, if any.
	var second *pgconn.FallbackConfig
	if len(cfg.Fallbacks) > 0 && cfg.Fallbacks[0].Host == cfg.Host && cfg.Fallbacks[0].Port == cfg.Port {
		second = cfg.Fallbacks[0]
	}
	switch {
	case cfg.TLSConfig == nil && second != nil && second.TLSConfig != nil:
		t.SSLMode = "allow"
	case cfg.TLSConfig == nil:
		t.SSLMode = "disable"
	case second != nil && second.TLSConfig == nil:
		t.SSLMode = "prefer"
	case cfg.TLSConfig.InsecureSkipVerify && cfg.TLSConfig.VerifyPeerCertificate == nil:
		t.SSLMode = "require"
	case cfg.TLSConfig.InsecureSkipVerify:
		t.SSLMode = "verify-ca"
	default:
		t.SSLMode = "verify-full"
	}
	return t
}

// TLSVerdict is the pure transport policy shared by doctor and install.
//
//	local hosts (loopback / unix socket)            → OK   (nothing on the network)
//	plaintext to a network host, not opted in       → FAIL (silent downgrade)
//	plaintext to a network host, explicitly chosen  → WARN (sslmode=disable|allow,
//	                                                        or allowPlaintext)
//	TLS negotiated but sslmode still permits a
//	downgrade (prefer/allow), or not yet connected  → WARN
//	TLS enforced (require / verify-ca / verify-full)→ OK
//
// allowPlaintext is the operator's explicit acknowledgement
// (AUTOSPEC_DB_ALLOW_PLAINTEXT=1); it downgrades FAIL to WARN, never to OK.
func TLSVerdict(t Transport, state TLSState, allowPlaintext bool) (Level, string) {
	mode := "sslmode=" + t.SSLMode
	if t.Local() {
		if state == TLSOn {
			return LevelOK, "in use (" + mode + ")"
		}
		return LevelOK, "not needed — loopback/unix socket, nothing crosses the network (" + mode + ")"
	}

	plaintext := state == TLSOff || (state == TLSUnknown && t.SSLMode == "disable")
	if plaintext {
		const exposure = "credentials and telemetry cross the network unencrypted"
		switch {
		case t.SSLMode == "disable" || t.SSLMode == "allow":
			return LevelWarn, fmt.Sprintf("not in use — plaintext explicitly configured (%s); %s", mode, exposure)
		case allowPlaintext:
			return LevelWarn, fmt.Sprintf("not in use — plaintext explicitly allowed (AUTOSPEC_DB_ALLOW_PLAINTEXT, %s); %s", mode, exposure)
		default:
			return LevelFail, fmt.Sprintf("not in use — %s silently fell back to plaintext; %s. "+
				"Enable TLS on the server and set sslmode=require, or acknowledge with AUTOSPEC_DB_ALLOW_PLAINTEXT=1", mode, exposure)
		}
	}

	if !t.EnforcesTLS() {
		if state == TLSOn {
			return LevelWarn, fmt.Sprintf("in use, but %s permits a silent downgrade to plaintext — set sslmode=require", mode)
		}
		return LevelWarn, fmt.Sprintf("unknown (no connection) — %s permits plaintext; set sslmode=require", mode)
	}
	if state == TLSUnknown {
		return LevelOK, fmt.Sprintf("enforced by %s (no connection to confirm)", mode)
	}
	if !t.VerifiesServer() {
		return LevelOK, fmt.Sprintf("in use (%s; encrypted, server certificate not verified)", mode)
	}
	return LevelOK, fmt.Sprintf("in use (%s)", mode)
}
