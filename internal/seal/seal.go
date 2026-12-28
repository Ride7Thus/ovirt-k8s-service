// Package seal encrypts the secrets kept in the database with a key of the service host, so that
// neither the database nor its backups hold them in the clear.
//
// The key file has one key per line, "<number> <32 bytes in base64>"; empty lines and lines that
// start with # are skipped. The key with the highest number encrypts, every one decrypts. Losing
// the file means losing the secrets.
package seal

import (
	"bufio"
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
)

// A sealed value: format (1 byte), number of the key (4 bytes), then the random nonce, the
// ciphertext and the tag, as cipher.NewGCMWithRandomNonce puts them.
const (
	format     = 1
	headerSize = 5
	keySize    = 32
)

// Keys are the keys of a key file.
type Keys struct {
	ciphers map[uint32]cipher.AEAD
	current uint32
}

// Load reads a key file. It must not be accessible to anyone but its owner.
func Load(path string) (*Keys, error) {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("there is no secret key file %s ([DATABASE] secret-key-file)", path)
	}
	if err != nil {
		return nil, fmt.Errorf("the secret key file: %w", err)
	}
	if mode := info.Mode().Perm(); mode&0o077 != 0 {
		return nil, fmt.Errorf("the secret key file %s has the mode %04o: only its owner may have access (chmod 0600)", path, mode)
	}
	data, err := os.ReadFile(path) // #nosec G304 -- the path is a setting of the service
	if err != nil {
		return nil, fmt.Errorf("the secret key file: %w", err)
	}
	keys, err := parse(data)
	if err != nil {
		return nil, fmt.Errorf("the secret key file %s: %w", path, err)
	}
	return keys, nil
}

// NewFile returns the content of a key file with one new key.
func NewFile() []byte {
	key := make([]byte, keySize)
	_, _ = rand.Read(key) // never fails
	return []byte("# The key of the secrets of ovirt-k8s-service in its database\n1 " + base64.StdEncoding.EncodeToString(key) + "\n")
}

// parse never shows a line in an error: it holds a key.
func parse(data []byte) (*Keys, error) {
	keys := &Keys{ciphers: map[uint32]cipher.AEAD{}}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for line := 1; scanner.Scan(); line++ {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 0 || strings.HasPrefix(fields[0], "#") {
			continue
		}
		if len(fields) != 2 {
			return nil, fmt.Errorf("line %d: not '<number> <key>'", line)
		}
		number, err := strconv.ParseUint(fields[0], 10, 32)
		if err != nil || number == 0 {
			return nil, fmt.Errorf("line %d: the number of the key must be 1 or more", line)
		}
		key, err := base64.StdEncoding.DecodeString(fields[1])
		if err != nil || len(key) != keySize {
			return nil, fmt.Errorf("line %d: the key must be %d bytes in base64", line, keySize)
		}
		n := uint32(number)
		if keys.ciphers[n] != nil {
			return nil, fmt.Errorf("line %d: there is another key %d", line, n)
		}
		block, err := aes.NewCipher(key)
		if err != nil {
			return nil, err
		}
		if keys.ciphers[n], err = cipher.NewGCMWithRandomNonce(block); err != nil {
			return nil, err
		}
		keys.current = max(keys.current, n)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if keys.current == 0 {
		return nil, errors.New("it has no key")
	}
	return keys, nil
}

// Seal encrypts a value. The place it is stored at (table, row, field) is authenticated with it:
// a sealed value moved to another place does not open.
func (k *Keys) Seal(value []byte, place ...string) []byte {
	aead := k.ciphers[k.current]
	header := make([]byte, headerSize, headerSize+len(value)+aead.Overhead())
	header[0] = format
	binary.BigEndian.PutUint32(header[1:], k.current)
	return aead.Seal(header, nil, value, additional(header, place)) // #nosec G407 -- the AEAD makes a random nonce itself
}

// Open decrypts a value sealed for the same place.
func (k *Keys) Open(sealed []byte, place ...string) ([]byte, error) {
	where := strings.Join(place, "/")
	if len(sealed) < headerSize || sealed[0] != format {
		return nil, fmt.Errorf("the secret %s is damaged", where)
	}
	number := binary.BigEndian.Uint32(sealed[1:headerSize])
	aead := k.ciphers[number]
	if aead == nil {
		return nil, fmt.Errorf("the secret %s needs the key %d, which the secret key file does not have", where, number)
	}
	value, err := aead.Open(nil, nil, sealed[headerSize:], additional(sealed[:headerSize], place))
	if err != nil {
		return nil, fmt.Errorf("the secret %s does not open: it is damaged, or the key %d is another one", where, number)
	}
	return value, nil
}

// additional is the header and the place; the lengths keep ("ab", "c") apart from ("a", "bc").
func additional(header []byte, place []string) []byte {
	data := bytes.Clone(header)
	for _, part := range place {
		data = binary.BigEndian.AppendUint64(data, uint64(len(part)))
		data = append(data, part...)
	}
	return data
}
