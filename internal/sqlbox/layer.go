package sqlbox

import (
	"errors"
	"strconv"
	"sync/atomic"

	sqlite3 "github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/vfs"
)

const (
	mainName    = "/table"
	journalName = mainName + "-journal"
)

// layer is all that one connection knows of files: the table, its journal, and files without a name. Nothing of it
// is on a disk, and no other name can be opened.
type layer struct {
	room    *room
	table   *file
	journal *file
	put     []*file // aside: the files without a name
	read    func()  // is called before the table is read, if it is set
}

// end empties every file but the table, also those that a connection that failed never closed.
func (l *layer) end() {
	for _, f := range append(l.put, l.journal) {
		if f != nil {
			_ = f.Truncate(0)
		}
	}
	l.put, l.journal = nil, nil
	l.room.end()
}

var layers atomic.Uint64

// register makes the layer known to SQLite under a name of its own.
func (l *layer) register() string {
	name := "sqlbox" + strconv.FormatUint(layers.Add(1), 10)
	vfs.Register(name, l)
	return name
}

func (l *layer) Open(name string, flags vfs.OpenFlag) (vfs.File, vfs.OpenFlag, error) {
	switch {
	case name == mainName && flags&vfs.OPEN_MAIN_DB != 0:
		return handle{l.table, false, l}, flags, nil
	case name == journalName && flags&vfs.OPEN_MAIN_JOURNAL != 0:
		if l.journal == nil {
			if flags&vfs.OPEN_CREATE == 0 {
				break
			}
			l.journal = &file{room: l.room}
		}
		return handle{l.journal, false, nil}, flags, nil
	case name == "":
		f := &file{room: l.room}
		l.put = append(l.put, f)
		return handle{f, true, nil}, flags | vfs.OPEN_MEMORY, nil
	}
	return nil, flags, sqlite3.CANTOPEN
}

func (l *layer) Delete(name string, _ bool) error {
	if name == journalName && l.journal != nil {
		_ = l.journal.Truncate(0)
		l.journal = nil
	}
	return nil
}

func (l *layer) Access(name string, _ vfs.AccessFlag) (bool, error) {
	return name == mainName || name == journalName && l.journal != nil, nil
}

func (l *layer) FullPathname(name string) (string, error) { return name, nil }

// handle is a file as SQLite has it open. One connection alone uses it, so there is nothing to lock.
type handle struct {
	*file
	temporary bool
	of        *layer // of the table alone
}

func (h handle) Close() error {
	if h.temporary {
		return h.Truncate(0)
	}
	return nil
}

func (h handle) ReadAt(p []byte, off int64) (int, error) {
	if h.of != nil && h.of.read != nil {
		h.of.read()
	}
	return h.file.ReadAt(p, off)
}

func (h handle) WriteAt(p []byte, off int64) (int, error) {
	n, err := h.file.WriteAt(p, off)
	return n, full(err)
}

func (h handle) Truncate(size int64) error { return full(h.file.Truncate(size)) }

func full(err error) error {
	if errors.Is(err, errFull) {
		return sqlite3.FULL
	}
	return err
}

func (h handle) Size() (int64, error)                          { return h.size, nil }
func (handle) Sync(vfs.SyncFlag) error                         { return nil }
func (handle) Lock(vfs.LockLevel) error                        { return nil }
func (handle) Unlock(vfs.LockLevel) error                      { return nil }
func (handle) CheckReservedLock() (bool, error)                { return false, nil }
func (handle) SectorSize() int                                 { return 0 }
func (handle) DeviceCharacteristics() vfs.DeviceCharacteristic { return vfs.IOCAP_POWERSAFE_OVERWRITE }
