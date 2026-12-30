package postgres

import (
	"crypto/rand"
	"crypto/sha256"
	"strings"
)

const (
	keyMark = "sw_"
	// keyLength includes the 26 characters, or 130 random bits, of rand.Text.
	keyLength = len(keyMark) + 26
	// prefixLength leaves 110 of the random bits secret.
	prefixLength = len(keyMark) + 4
)

func newKey() string { return keyMark + rand.Text() }

// hashKey needs no salt or slow function, since keys are random and long. It
// refuses anything that cannot be a key, which saves a query.
func hashKey(key string) ([]byte, bool) {
	if len(key) != keyLength || !strings.HasPrefix(key, keyMark) {
		return nil, false
	}
	hash := sha256.Sum256([]byte(key))
	return hash[:], true
}

// newID marks an ID with its kind, so that a mix-up is easy to see.
func newID(kind string) string { return kind + "_" + rand.Text() }
