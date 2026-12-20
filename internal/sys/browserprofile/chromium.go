package browserprofile

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha1"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"

	"crypto/pbkdf2"
)

const (
	// chromiumEpochOffsetSeconds is the offset between 1601-01-01 and 1970-01-01.
	chromiumEpochOffsetSeconds int64 = 11644473600
	chromiumPBKDF2Salt               = "saltysalt"
	chromiumAESBlockSize             = 16
)

var chromiumCBCIV = []byte("                ") // 16 ASCII spaces

func readChromiumCookies(spec BrowserSpec, profile Profile, opts ReadOptions) ([]Cookie, error) {
	dbPath := chromiumCookieDBPath(profile.Dir)
	if dbPath == "" {
		return nil, fmt.Errorf("%w: %s", ErrCookieDBNotFound, profile.Dir)
	}
	db, cleanup, err := openSQLiteSnapshot(dbPath)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	dbVersion := readChromiumMetaVersion(db)

	rows, err := db.Query(`SELECT host_key, name, value, encrypted_value, path, expires_utc, is_secure, is_httponly, samesite FROM cookies`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	return scanChromiumRows(rows, spec, dbVersion, opts, nil)
}

type chromiumDecryptor func(prefix string, hostKey string, ciphertext []byte, dbVersion int) (string, error)

func scanChromiumRows(rows *sql.Rows, spec BrowserSpec, dbVersion int, opts ReadOptions, customDecrypt chromiumDecryptor) ([]Cookie, error) {
	now := opts.Now
	var (
		out       []Cookie
		decryptFn = customDecrypt
	)
	for rows.Next() {
		var (
			hostKey, name, plainVal, path string
			encVal                        []byte
			expiresUTC                    int64
			isSecure, isHTTPOnly, ss      int
		)
		if err := rows.Scan(&hostKey, &name, &plainVal, &encVal, &path, &expiresUTC, &isSecure, &isHTTPOnly, &ss); err != nil {
			return nil, err
		}
		if name == "" || !MatchDomain(hostKey, opts.Domains) {
			continue
		}
		var exp time.Time
		if expiresUTC > 0 {
			exp = chromiumTimestampToTime(expiresUTC)
			if exp.Before(now) {
				continue
			}
		}

		val := plainVal
		if val == "" && len(encVal) > 0 {
			if len(encVal) <= 3 {
				continue
			}
			prefix := string(encVal[:3])
			if decryptFn == nil {
				var err error
				decryptFn, err = newPlatformChromiumDecryptor(spec)
				if err != nil {
					return nil, err
				}
			}
			dec, err := decryptFn(prefix, hostKey, encVal[3:], dbVersion)
			if err != nil {
				if errors.Is(err, ErrDecryptionUnsupported) {
					return nil, err
				}
				continue
			}
			val = dec
		}

		if path == "" {
			path = "/"
		}
		out = append(out, Cookie{
			Name:     name,
			Value:    val,
			Domain:   hostKey,
			Path:     path,
			Expires:  exp,
			Secure:   isSecure != 0,
			HTTPOnly: isHTTPOnly != 0,
			SameSite: chromiumSameSite(ss),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func readChromiumMetaVersion(db *sql.DB) int {
	var raw string
	if err := db.QueryRow(`SELECT value FROM meta WHERE key = 'version'`).Scan(&raw); err != nil {
		return 0
	}
	v, _ := strconv.Atoi(raw)
	return v
}

func chromiumTimestampToTime(microsSince1601 int64) time.Time {
	secs := microsSince1601/1_000_000 - chromiumEpochOffsetSeconds
	remMicros := microsSince1601 % 1_000_000
	return time.Unix(secs, remMicros*1000).UTC()
}

func chromiumSameSite(v int) SameSite {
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

// deriveChromiumAESKey derives the 16-byte AES-128 key used by macOS and Linux
// Chromium cookie encryption via PBKDF2-HMAC-SHA1.
func deriveChromiumAESKey(password string, iterations int) ([]byte, error) {
	return pbkdf2.Key(sha1.New, password, []byte(chromiumPBKDF2Salt), iterations, chromiumAESBlockSize)
}

// decryptChromiumAES128CBC decrypts a v10/v11 Chromium cookie payload using
// AES-128-CBC with the 16-space IV, strips PKCS#7 padding, and removes the
// 32-byte SHA256(host_key) prefix added in Chrome v130+ (DB version >= 24).
func decryptChromiumAES128CBC(key []byte, hostKey string, ciphertext []byte, dbVersion int) (string, error) {
	if len(ciphertext) == 0 || len(ciphertext)%aes.BlockSize != 0 {
		return "", errors.New("invalid chromium cookie ciphertext length")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	plain := make([]byte, len(ciphertext))
	cipher.NewCBCDecrypter(block, chromiumCBCIV).CryptBlocks(plain, ciphertext)

	plain, err = stripPKCS7Padding(plain, aes.BlockSize)
	if err != nil {
		return "", err
	}
	// Chrome v130+ (cookies DB meta version >= 24) prepends SHA256(host_key)
	// before the cookie value. Verify the exact digest match so both v24+ and
	// older databases decode cleanly without corrupting 32+ byte values.
	if len(plain) >= sha256.Size {
		sum := sha256.Sum256([]byte(hostKey))
		if bytes.Equal(plain[:sha256.Size], sum[:]) {
			plain = plain[sha256.Size:]
		} else if dbVersion >= 24 {
			return "", errors.New("chromium v24+ cookie host digest mismatch")
		}
	}
	return string(plain), nil
}

func stripPKCS7Padding(data []byte, blockSize int) ([]byte, error) {
	if len(data) == 0 || len(data)%blockSize != 0 {
		return nil, errors.New("invalid padded length")
	}
	pad := int(data[len(data)-1])
	if pad == 0 || pad > blockSize || pad > len(data) {
		return nil, errors.New("invalid pkcs7 padding")
	}
	for _, b := range data[len(data)-pad:] {
		if int(b) != pad {
			return nil, errors.New("corrupt pkcs7 padding")
		}
	}
	return data[:len(data)-pad], nil
}
