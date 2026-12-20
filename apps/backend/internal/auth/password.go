package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/crypto/argon2"
)

const (
	argonMemoryKB   uint32 = 64 * 1024 // 64 MiB
	argonIterations uint32 = 3
	argonThreads    uint8  = 2
	argonKeyLen     uint32 = 32
	argonSaltLen           = 16

	minPasswordBytes = 8
	maxPasswordBytes = 1024

	minArgonMemoryKB uint32 = 1024       // 1 MiB
	maxArgonMemoryKB uint32 = 256 * 1024 // 256 MiB
	minArgonIter     uint32 = 1
	maxArgonIter     uint32 = 16
	minArgonThreads  uint8  = 1
	maxArgonThreads  uint8  = 16
	minArgonSaltLen         = 8
	maxArgonSaltLen         = 64
	minArgonKeyLen          = 16
	maxArgonKeyLen          = 128
)

var expectedArgonVersion = fmt.Sprintf("v=%d", argon2.Version)

// HashPassword hashes a plaintext password with Argon2id in PHC string format.
func HashPassword(password string) (string, error) {
	if len(password) < minPasswordBytes {
		return "", errors.New("password must be at least 8 characters")
	}
	if len(password) > maxPasswordBytes {
		return "", fmt.Errorf("password must not exceed %d bytes", maxPasswordBytes)
	}
	salt := make([]byte, argonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generate salt: %w", err)
	}
	key := argon2.IDKey([]byte(password), salt, argonIterations, argonMemoryKB, argonThreads, argonKeyLen)
	return fmt.Sprintf(
		"$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version,
		argonMemoryKB,
		argonIterations,
		argonThreads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key),
	), nil
}

// VerifyPassword checks password against an Argon2id PHC hash in constant time.
func VerifyPassword(password, encoded string) bool {
	if len(password) == 0 || len(password) > maxPasswordBytes {
		return false
	}

	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" || parts[2] != expectedArgonVersion {
		return false
	}

	var (
		mem     uint32
		iter    uint32
		threads uint8
		seenM   bool
		seenT   bool
		seenP   bool
	)
	for _, kv := range strings.Split(parts[3], ",") {
		pair := strings.SplitN(kv, "=", 2)
		if len(pair) != 2 {
			return false
		}
		switch pair[0] {
		case "m":
			if seenM {
				return false
			}
			v, err := strconv.ParseUint(pair[1], 10, 32)
			if err != nil {
				return false
			}
			mem = uint32(v)
			seenM = true
		case "t":
			if seenT {
				return false
			}
			v, err := strconv.ParseUint(pair[1], 10, 32)
			if err != nil {
				return false
			}
			iter = uint32(v)
			seenT = true
		case "p":
			if seenP {
				return false
			}
			v, err := strconv.ParseUint(pair[1], 10, 8)
			if err != nil {
				return false
			}
			threads = uint8(v)
			seenP = true
		default:
			return false
		}
	}
	if !seenM || !seenT || !seenP {
		return false
	}
	if mem < minArgonMemoryKB || mem > maxArgonMemoryKB ||
		iter < minArgonIter || iter > maxArgonIter ||
		threads < minArgonThreads || threads > maxArgonThreads {
		return false
	}

	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil || len(salt) < minArgonSaltLen || len(salt) > maxArgonSaltLen {
		return false
	}
	expected, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(expected) < minArgonKeyLen || len(expected) > maxArgonKeyLen {
		return false
	}

	actual := argon2.IDKey([]byte(password), salt, iter, mem, threads, uint32(len(expected)))
	return subtle.ConstantTimeCompare(actual, expected) == 1
}
