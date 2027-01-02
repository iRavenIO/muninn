package space

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base32"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/tink-crypto/tink-go/v2/daead/subtle"
)

// The names of the objects of an area. docs/measurements.md has the trial that decided on them.
const (
	longestPart  = 254 // of a stored name, one less than stores take, for the sign of an object
	sealedUpTo   = 600 // characters of a stored name; what comes after them is hashed
	longestName  = 800
	hashedMarker = "-" // not in the alphabet of base32
	// objectMarker ends the name of an object, so that an object and a folder of the same name are two things in the store.
	objectMarker = "."

	// MostKey is how long a key of an area may be, in bytes.
	MostKey = 1024
)

var (
	errAreaKey  = errors.New("space: not a key of an area")
	errAreaLong = errors.New("space: the key has no stored name that fits")
	plain32     = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)
)

// names gives each part of a key, which is what stands between two slashes, a name that is the same each time and shows nothing. A
// part is sealed while there is room for it and hashed otherwise. The choice follows from the key down to the part, so every key of
// a folder gives the folder the same name.
type names struct {
	siv  *subtle.AESSIV
	hash []byte
}

func newNames(spaceKey []byte) (names, error) {
	b, err := hkdf.Key(sha256.New, spaceKey, nil, "odin-muninn-s3-names-v1", 96)
	if err != nil {
		return names{}, err
	}
	siv, err := subtle.NewAESSIV(b[:64])
	return names{siv, b[64:]}, err
}

// name gives the stored name of a part. above is the key down to it with its last slash, and used the length of the name of that.
func (n names) name(above string, used int, part string) (string, error) {
	if l := plain32.EncodedLen(len(part) + 16); l <= longestPart && used+1+l <= sealedUpTo {
		b, err := n.siv.EncryptDeterministically([]byte(part), []byte(above))
		return plain32.EncodeToString(b), err
	}
	m := hmac.New(sha256.New, n.hash)
	m.Write([]byte(above + part))
	return hashedMarker + plain32.EncodeToString(m.Sum(nil)[:20]), nil
}

// part opens a stored name. It gives false for a hashed one, and for a name that is not of this area.
func (n names) part(above, name string) (string, bool) {
	b, err := plain32.DecodeString(name)
	if err != nil {
		return "", false
	}
	b, err = n.siv.DecryptDeterministically(b, []byte(above))
	return string(b), err == nil
}

// folder gives the stored name of a folder, from its key with the slash at its end. That of the area itself is empty.
func (n names) folder(key string) (string, error) {
	var b strings.Builder
	from := 0
	for p := range strings.SplitAfterSeq(key, "/") {
		if p == "" {
			break
		}
		name, err := n.name(key[:from], b.Len(), strings.TrimSuffix(p, "/"))
		if err != nil {
			return "", err
		}
		b.WriteString(name + "/")
		from += len(p)
	}
	return b.String(), nil
}

// object gives the stored name of an object.
func (n names) object(key string) (string, error) {
	if !AreaKey(key) {
		return "", errAreaKey
	}
	above := key[:strings.LastIndexByte(key, '/')+1]
	in, err := n.folder(above)
	if err != nil {
		return "", err
	}
	name, err := n.name(above, len(in), key[len(above):])
	if err == nil && len(in)+len(name) >= longestName {
		err = errAreaLong
	}
	return in + name + objectMarker, err
}

// AreaKey tells whether a text can be the key of an object in an area.
func AreaKey(key string) bool {
	if key == "" || len(key) > MostKey || !utf8.ValidString(key) {
		return false
	}
	for part := range strings.SplitSeq(key, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

// key opens the stored name of an object. It gives false when a part of it is hashed.
func (n names) key(name string) (string, bool) {
	above := ""
	for one := range strings.SplitAfterSeq(strings.TrimSuffix(name, objectMarker), "/") {
		part, ok := n.part(above, strings.TrimSuffix(one, "/"))
		if !ok {
			return "", false
		}
		if above += part; strings.HasSuffix(one, "/") {
			above += "/"
		}
	}
	return above, true
}
