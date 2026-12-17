package fs_clone

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"

	"golang.org/x/sync/errgroup"
)

// copyFanout bounds how many regular-file copies run concurrently
// inside one copyPath call. Bring-in trees are typically node_modules
// / vendor style — tens of thousands of small files where per-file
// syscall latency, not bandwidth, dominates — so the fan-out recovers
// most of the wall-clock without flooding the page cache or fd table.
// Scaled with core count (a proxy for the host's I/O parallelism) since
// syscall-bound copies benefit from more in-flight work than a fixed 8
// on bigger machines; floored at 8 (the prior constant) and capped at
// 16 so the fd table and page cache stay bounded, especially given this
// multiplies with bringInEntryFanout across concurrent entries.
func copyFanout() int {
	n := runtime.NumCPU()
	switch {
	case n < 8:
		return 8
	case n > 16:
		return 16
	default:
		return n
	}
}

type devicePair struct {
	src uint64
	dst uint64
}

var (
	supportedMu    sync.Mutex
	supportedCache = map[devicePair]bool{}
)

// Supported reports whether a reflink copy works between srcDir and
// dstDir. The answer is probed once per pair of source and destination
// devices and cached for the process lifetime.
func Supported(srcDir, dstDir string) bool {
	srcDev, ok := dirDevice(srcDir)
	if !ok {
		return false
	}
	dstDev, ok := dirDevice(dstDir)
	if !ok {
		return false
	}
	key := devicePair{src: srcDev, dst: dstDev}
	supportedMu.Lock()
	if cached, ok := supportedCache[key]; ok {
		supportedMu.Unlock()
		return cached
	}
	supportedMu.Unlock()
	supported := probeClone(srcDir, dstDir)
	supportedMu.Lock()
	supportedCache[key] = supported
	supportedMu.Unlock()
	return supported
}

func dirDevice(dir string) (uint64, bool) {
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return 0, false
	}
	return deviceOf(info)
}

// CopyTree copies src → dst, returning the count of regular files
// written and total bytes copied (for observability). Regular files
// are copied with the source's mode preserved — reflinked when the
// filesystem supports it, byte-for-byte otherwise — and fan out across
// copyFanout workers; directories are recursed; symlinks in the source
// tree are recreated as symlinks pointing at the same target (counted
// as a file, 0 bytes). Directory structure and symlinks are created
// synchronously during the walk so every queued file copy already has
// its parent directory in place.
func CopyTree(ctx context.Context, src, dst string, info os.FileInfo) (files int, bytes int64, err error) {
	var (
		nFiles atomic.Int64
		nBytes atomic.Int64
	)
	// errgroup.WithContext so a cancelled parent ctx (teardown preempting
	// an in-flight finalize) aborts queued + pending file copies instead of
	// draining the whole fan-out.
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(copyFanout())
	walkErr := copyWalk(gctx, src, dst, info, g, &nFiles, &nBytes)
	copyErr := g.Wait()
	if walkErr == nil {
		walkErr = copyErr
	}
	return int(nFiles.Load()), nBytes.Load(), walkErr
}

// copyWalk recursively materializes dirs + symlinks inline and queues
// regular-file copies on g. Counters track successful work only.
// ctx is checked at each node so a cancellation aborts the walk mid-tree.
func copyWalk(ctx context.Context, src, dst string, info os.FileInfo, g *errgroup.Group, files, bytes *atomic.Int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	mode := info.Mode()
	switch {
	case mode&os.ModeSymlink != 0:
		target, err := os.Readlink(src)
		if err != nil {
			return err
		}
		if err := os.Symlink(target, dst); err != nil {
			return err
		}
		files.Add(1)
		return nil
	case mode.IsDir():
		if err := os.MkdirAll(dst, mode.Perm()); err != nil {
			return err
		}
		entries, err := os.ReadDir(src)
		if err != nil {
			return err
		}
		for _, e := range entries {
			childSrc := filepath.Join(src, e.Name())
			childDst := filepath.Join(dst, e.Name())
			childInfo, err := os.Lstat(childSrc)
			if err != nil {
				return err
			}
			if err := copyWalk(ctx, childSrc, childDst, childInfo, g, files, bytes); err != nil {
				return err
			}
		}
		return nil
	case mode.IsRegular():
		perm := mode.Perm()
		g.Go(func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			n, err := CopyFile(src, dst, perm)
			if err != nil {
				return err
			}
			files.Add(1)
			bytes.Add(n)
			return nil
		})
		return nil
	default:
		return fmt.Errorf("unsupported file type for %s (mode=%v)", src, mode)
	}
}

// CopyFile copies src → dst and returns the bytes written.
// It first attempts a pre-create APFS clone (constant-time COW — see
// tryPathClone), then a reflink clone into the opened fd (btrfs/XFS —
// see cloneFile), falling back to a streamed io.Copy when neither
// filesystem supports it.
func CopyFile(src, dst string, perm os.FileMode) (int64, error) {
	if n, cloned := tryPathClone(src, dst, perm); cloned {
		return n, nil
	}
	sf, err := os.Open(src)
	if err != nil {
		return 0, err
	}
	defer func() { _ = sf.Close() }()
	df, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return 0, err
	}
	var n int64
	if cloneErr := cloneFile(df, sf); cloneErr == nil {
		if st, err := sf.Stat(); err == nil {
			n = st.Size()
		}
	} else {
		n, err = io.Copy(df, sf)
		if err != nil {
			_ = df.Close()
			return n, err
		}
	}
	// Check the close: a deferred close would swallow a failed final
	// flush, leaving dst silently truncated.
	if err := df.Close(); err != nil {
		return n, fmt.Errorf("finalize copy %s: %w", dst, err)
	}
	return n, nil
}
