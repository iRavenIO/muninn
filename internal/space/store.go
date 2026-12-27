// Package space reads and writes the objects of one space.
package space

import (
	"crypto/rand"
	"errors"
	"fmt"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/odin/pkg/ids"
)

// HeaderName is the name of a space's header under its prefix.
const HeaderName = "space"

const (
	kindUser   = "user"
	kindShared = "shared"
)

// ID names one space: the installation's tenant and the user or the shared space it belongs to.
type ID struct{ tenant, owner, kind, dir string }

// NewID takes a user's id, for that user's space, or a shared space's id. Nothing else gets into a name.
func NewID(tenant, owner string) (ID, error) {
	switch {
	case !ids.Valid(tenant, domain.TenantPrefix):
	case ids.Valid(owner, domain.UserPrefix):
		return ID{tenant, owner, kindUser, "u/"}, nil
	case ids.Valid(owner, domain.SpacePrefix):
		return ID{tenant, owner, kindShared, "s/"}, nil
	}
	return ID{}, errors.New("space: not the id of a space")
}

// Owner is the user's id or the shared space's id.
func (i ID) Owner() string { return i.owner }

// Shared says whether it is a shared space.
func (i ID) Shared() bool { return i.kind == kindShared }

// Prefix is the space's whole prefix in the bucket. It is the context that seals the space key.
func (i ID) Prefix() string { return i.tenant + "/muninn/" + i.dir + i.owner + "/" }

// Key is where the store that is opened for the tenant and Muninn has the object with this name.
func (i ID) Key(name string) string { return i.dir + i.owner + "/" + name }

// Object is the full name of an object, which its encryption is bound to.
func (i ID) Object(name string) string { return i.Prefix() + name }

// LogName is the name of the commit with this number.
func LogName(number uint64) string { return fmt.Sprintf("log/%012d", number) }

// SnapName is the name of the snapshot after the commit with this number.
func SnapName(number uint64) string { return fmt.Sprintf("snap/%012d", number) }

// VersionName draws a name for the bytes of one version of a file. The random ending keeps two writers that start
// from the same version from writing the same name.
func VersionName(file string, version int) (string, error) {
	if !ids.Valid(file, domain.FilePrefix) || version < 1 {
		return "", errors.New("space: not a version of a file")
	}
	end := make([]byte, 4)
	_, _ = rand.Read(end) // never returns an error
	return fmt.Sprintf("v/%s/%d-%x", file, version, end), nil
}
