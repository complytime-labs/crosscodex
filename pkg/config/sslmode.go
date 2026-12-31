package config

import (
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// sslModes are the values of database.ssl_mode, PostgreSQL's sslmode, in the
// order PostgreSQL documents them.
var sslModes = []string{"disable", "allow", "prefer", "require", "verify-ca", "verify-full"}

// sslModeStrength ranks an sslmode by what it guarantees. The first three
// guarantee nothing: each connects without TLS when the server has none. An
// unknown mode ranks with them.
func sslModeStrength(mode string) int {
	return max(0, slices.Index(sslModes, mode)-slices.Index(sslModes, "prefer"))
}

// databaseDSN is one configured PostgreSQL DSN and its setting.
type databaseDSN struct {
	path string
	dsn  *string
}

// databaseDSNs lists every DSN database.ssl_mode applies to. backup.dsn is
// one: it reaches the same server as database.dsn.
func databaseDSNs(cfg *Config) []databaseDSN {
	return []databaseDSN{
		{"database.dsn", &cfg.Database.DSN},
		{"database.migration_dsn", &cfg.Database.MigrationDSN},
		{"database.graph_dsn", &cfg.Database.GraphDSN},
		{"database.purge_dsn", &cfg.Database.PurgeDSN},
		{"database.tenant_admin_dsn", &cfg.Database.TenantAdminDSN},
		{"backup.dsn", &cfg.Backup.DSN},
	}
}

// validateDatabase checks database.ssl_mode and refuses a DSN whose own
// sslmode guarantees less: one of the two settings is wrong, and connecting
// with the weaker one would leave the other looking as if it held.
func validateDatabase(cfg *Config, tracker *sourceTracker) error {
	mode := cfg.Database.SSLMode
	if mode == "" {
		return nil
	}
	if !slices.Contains(sslModes, mode) {
		return fieldErrorf("database.ssl_mode", "database.ssl_mode %q%s must be one of %s: %w",
			mode, formatSource(tracker, "database.ssl_mode"), strings.Join(sslModes, ", "), ErrInvalidConfig)
	}
	var p problems
	for _, d := range databaseDSNs(cfg) {
		if *d.dsn == "" {
			continue
		}
		own, err := dsnSSLMode(*d.dsn)
		if err != nil {
			// Under a mode that guarantees nothing there is nothing to
			// enforce, and the driver reports the malformed DSN itself.
			if sslModeStrength(mode) > 0 {
				p.add(d.path, "%s%s cannot be read, so database.ssl_mode %q cannot be applied to it: %w. Write it as postgres://user:password@host:port/database, with special characters percent-encoded: %w",
					d.path, formatSource(tracker, d.path), mode, err, ErrInvalidConfig)
			}
			continue
		}
		if own != "" && sslModeStrength(own) < sslModeStrength(mode) {
			p.add(d.path, "%s asks for sslmode %q%s, which is weaker than database.ssl_mode %q%s: remove sslmode from the DSN to use database.ssl_mode, or lower database.ssl_mode if the weaker connection is intended: %w",
				d.path, own, formatSource(tracker, d.path), mode, formatSource(tracker, "database.ssl_mode"), ErrInvalidConfig)
		}
	}
	return p.err()
}

// applySSLMode adds database.ssl_mode to every DSN that names no sslmode of
// its own. Call it on a config validateDatabase accepted. The default,
// prefer, is the driver's own and is left out, so that PGSSLMODE still
// applies.
func applySSLMode(cfg *Config) {
	mode := cfg.Database.SSLMode
	if mode == "" || mode == "prefer" {
		return
	}
	for _, d := range databaseDSNs(cfg) {
		dsn := *d.dsn
		if dsn == "" {
			continue
		}
		if own, err := dsnSSLMode(dsn); err != nil || own != "" {
			continue
		}
		switch {
		case !isDSNURL(dsn):
			*d.dsn = strings.TrimRight(dsn, " ") + " sslmode=" + mode
		case !strings.Contains(dsn, "?"):
			*d.dsn = dsn + "?sslmode=" + mode
		case strings.HasSuffix(dsn, "?") || strings.HasSuffix(dsn, "&"):
			*d.dsn = dsn + "sslmode=" + mode
		default:
			*d.dsn = dsn + "&sslmode=" + mode
		}
	}
}

func isDSNURL(dsn string) bool {
	return strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://")
}

// dsnKeywordRe matches one keyword=value pair of a keyword/value DSN. It
// consumes quoted and escaped values whole, so text inside a password is
// never taken for a setting.
var dsnKeywordRe = regexp.MustCompile(`([^\s=]+)\s*=\s*('(?:[^'\\]|\\.)*'|(?:[^\s\\]|\\.)*)`)

// dsnSSLMode returns the sslmode dsn itself asks for, or "" when it names
// none. A URL may name it twice; the weakest is returned, since which one the
// driver uses is its own choice. A keyword/value DSN uses the last. Errors
// never quote the DSN, which may hold a password.
func dsnSSLMode(dsn string) (string, error) {
	if !isDSNURL(dsn) {
		pairs := dsnKeywordRe.FindAllStringSubmatch(dsn, -1)
		if len(pairs) == 0 {
			return "", errors.New("it is neither a postgres:// URL nor keyword=value pairs")
		}
		mode := ""
		for _, kv := range pairs {
			if kv[1] == "sslmode" {
				mode = strings.Trim(kv[2], "'")
			}
		}
		return mode, nil
	}
	u, err := url.Parse(dsn)
	if err != nil {
		return "", errors.New("it is not a valid URL")
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return "", errors.New("its query string is malformed")
	}
	modes := query["sslmode"]
	if slices.Contains(query["ssl"], "true") { // the driver's alias
		modes = append(modes, "require")
	}
	if len(modes) == 0 {
		return "", nil
	}
	return slices.MinFunc(modes, func(a, b string) int { return sslModeStrength(a) - sslModeStrength(b) }), nil
}
