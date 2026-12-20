package browserprofile

import (
	"database/sql"
	"path/filepath"
	"strings"
	"time"
)

func readGeckoCookies(profile Profile, opts ReadOptions) ([]Cookie, error) {
	dbPath := filepath.Join(profile.Dir, "cookies.sqlite")
	db, cleanup, err := openSQLiteSnapshot(dbPath)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	rows, err := db.Query(`SELECT name, value, host, path, expiry, isSecure, isHttpOnly, sameSite FROM moz_cookies`)
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "samesite") {
		rows, err = db.Query(`SELECT name, value, host, path, expiry, isSecure, isHttpOnly, 0 FROM moz_cookies`)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	return scanGeckoRows(rows, opts)
}

func scanGeckoRows(rows *sql.Rows, opts ReadOptions) ([]Cookie, error) {
	now := opts.Now
	var out []Cookie
	for rows.Next() {
		var (
			name, value, host, path  string
			expiry                   int64
			isSecure, isHTTPOnly, ss int
		)
		if err := rows.Scan(&name, &value, &host, &path, &expiry, &isSecure, &isHTTPOnly, &ss); err != nil {
			return nil, err
		}
		if name == "" || !MatchDomain(host, opts.Domains) {
			continue
		}
		var exp time.Time
		if expiry > 0 {
			// Gecko stores expiry in seconds since Unix epoch; guard against
			// millisecond timestamps if present in newer/custom builds.
			if expiry > 1_000_000_000_000 {
				exp = time.UnixMilli(expiry).UTC()
			} else {
				exp = time.Unix(expiry, 0).UTC()
			}
			if exp.Before(now) {
				continue
			}
		}
		if path == "" {
			path = "/"
		}
		out = append(out, Cookie{
			Name:     name,
			Value:    value,
			Domain:   host,
			Path:     path,
			Expires:  exp,
			Secure:   isSecure != 0,
			HTTPOnly: isHTTPOnly != 0,
			SameSite: geckoSameSite(ss),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func geckoSameSite(v int) SameSite {
	switch v {
	case 0:
		return SameSiteNone
	case 1:
		return SameSiteLax
	case 2:
		return SameSiteStrict
	default:
		return SameSiteDefault
	}
}
