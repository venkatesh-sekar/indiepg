package migrate

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"time"

	"github.com/venkatesh-sekar/indiepg/internal/core"
)

// minDiskHeadroom is the free space an import leaves alone on every disk it writes
// to. PostgreSQL stops when it cannot write its WAL, so a full disk takes down every
// database on the server and not only the import. The checks before an import keep
// at least this much on top of what it is expected to need, and guardDisk ends the
// import when less is left. It is more than a fast disk can take between two looks.
const minDiskHeadroom int64 = 512 << 20

// diskLookEvery is how often guardDisk looks at the free space.
const diskLookEvery = 200 * time.Millisecond

// errDiskLow marks the error of an import that guardDisk ended.
var errDiskLow = errors.New("the free disk space fell below the reserve")

// guardDisk returns a context that ends when an import leaves less than
// minDiskHeadroom free on a disk it writes to: the one with its temporary files and,
// for the PostgreSQL of this server, those with the data directory and the WAL. The
// checks before an import only know an estimate: a dump does not tell how large its
// indexes get, a compressed one can hold any amount of data, and everything else on
// the server writes too.
//
// The returned function ends the guard. It gives back ctx for the steps that follow,
// or, when the guard has ended the import, the ended context and the reason.
func (o *Orchestrator) guardDisk(ctx context.Context, tgt ConnInfo) (context.Context, func() (context.Context, error)) {
	type disk struct{ what, path string }
	var disks []disk
	if o.diskFree != nil {
		if tgt.Local() {
			if dir, err := o.engine.DataDirectory(ctx, tgt); err != nil || dir == "" {
				o.log.Warn("could not find the PostgreSQL data directory to watch its free space", "error", err)
			} else {
				disks = append(disks, disk{"PostgreSQL data disk", dir}, disk{"disk with the PostgreSQL WAL", filepath.Join(dir, "pg_wal")})
			}
		}
		if o.workDir != "" {
			disks = append(disks, disk{"disk with the temporary files of the import", o.workDir})
		}
	}
	guarded, end := context.WithCancelCause(ctx)
	// look reports whether there is anything left to look at.
	look := func() bool {
		for i := 0; i < len(disks); i++ {
			d := disks[i]
			free, err := o.diskFree(d.path)
			if err != nil {
				o.log.Warn("could not measure free disk space during the import", "dir", d.path, "error", err)
				disks = append(disks[:i], disks[i+1:]...)
				i--
				continue
			}
			if free < uint64(minDiskHeadroom) {
				o.log.Warn("the import is stopped, because the disk is almost full", "dir", d.path, "free_bytes", free)
				end(core.ValidationError(
					"the import was stopped because the %s (%s) is almost full: %d MiB is free, and the last %d MiB are kept so that PostgreSQL can go on working",
					d.what, d.path, free>>20, minDiskHeadroom>>20).
					WithHint("free up disk space on this server (or grow the volume), then retry").Wrap(errDiskLow))
				return false
			}
		}
		return len(disks) > 0
	}
	quit, ended := make(chan struct{}), make(chan struct{})
	if look() {
		go func() {
			defer close(ended)
			tick := time.NewTicker(diskLookEvery)
			defer tick.Stop()
			for {
				select {
				case <-quit:
					return
				case <-guarded.Done():
					return
				case <-tick.C:
					if !look() {
						return
					}
				}
			}
		}()
	} else {
		close(ended)
	}
	var once sync.Once
	return guarded, func() (context.Context, error) {
		once.Do(func() { close(quit) })
		<-ended
		if why := context.Cause(guarded); errors.Is(why, errDiskLow) {
			return guarded, why
		}
		end(nil)
		return ctx, nil
	}
}

// diskCause returns the reason when guardDisk ended ctx, in place of the error of
// the command that was killed for it, and err otherwise.
func diskCause(ctx context.Context, err error) error {
	if why := context.Cause(ctx); errors.Is(why, errDiskLow) && !errors.Is(err, errDiskLow) {
		return why
	}
	return err
}
