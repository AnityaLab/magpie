package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DSH's own profile writers (@deepseek-ai/dsh-atomic-write's withFileLock,
// used by dsh-config-editor and dshmarket) serialize writes to a profile's
// files under <profile>/package.json.lock using atomic O_CREATE|O_EXCL
// lockfile creation with the holder's PID. Magpie coordinates on the same
// lock file so concurrent edits to <profile>/cordis.patch.yml do not hit
// PATCH_CHANGED conflicts, lost updates, or Windows lock contention (#12033).

var (
	// dshLockWait bounds how long magpie waits for <profile>/package.json.lock.
	dshLockWait = 10 * time.Second
	// dshLockStale is how old a lock file without a verifiable live PID
	// (empty, corrupt, unreadable, uncheckable, or from another PID
	// namespace such as WSL) must be before magpie treats it as stale. A
	// local lock whose PID is known to be dead is recovered immediately;
	// one whose PID is known to be alive is never removed.
	dshLockStale = 30 * time.Second
	// dshLockGuardStale is how old a stale-lock recovery guard (.reap) must
	// be before another process removes it as abandoned.
	dshLockGuardStale = 10 * time.Second
	// dshLockBackoffStart and dshLockBackoffMax bound the exponential
	// backoff between acquisition attempts.
	dshLockBackoffStart = 10 * time.Millisecond
	dshLockBackoffMax   = 200 * time.Millisecond
	// dshLockNow is the clock used for stale-lock age checks; a var for tests.
	dshLockNow = time.Now
	// dshLockPIDAlive reports whether pid is running on this machine, and
	// whether that could be determined; a var for tests.
	dshLockPIDAlive = dshPIDAlive
)

// dshProfileLockPath returns <profile>/package.json.lock for a profile's
// cordis.patch.yml, or "" for non-profile files (home patch, config.yaml).
func dshProfileLockPath(f string) string {
	if filepath.Base(f) != "cordis.patch.yml" || !dshProfileList(f) {
		return ""
	}
	return filepath.Join(filepath.Dir(f), "package.json.lock")
}

// LockDshProfile acquires DSH's cross-process profile lock
// (<profile>/package.json.lock) when patch is a profile's cordis.patch.yml,
// returning a no-op unlock for non-profile files (home patch, config.yaml).
// Pass localPIDs=false when patch lives in another PID namespace (such as
// WSL) so stale detection uses mtime rather than probing host PIDs.
func LockDshProfile(ctx context.Context, patch string, localPIDs bool) (func(), error) {
	lockPath := dshProfileLockPath(patch)
	if lockPath == "" {
		return func() {}, nil
	}
	return dshLockProfile(ctx, lockPath, localPIDs)
}

// dshLockProfile acquires DSH's cross-process profile lock at path using
// atomic O_CREATE|O_EXCL lockfile creation containing the current PID.
// The returned unlock function removes the lock file only if it is still
// the exact file created by this acquisition.
func dshLockProfile(ctx context.Context, path string, localPIDs bool) (func(), error) {
	deadline := time.Now().Add(dshLockWait)
	backoff := dshLockBackoffStart
	pidBytes := []byte(strconv.Itoa(os.Getpid()))

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_, werr := f.Write(pidBytes)
			ownStat, serr := f.Stat()
			cerr := f.Close()
			if werr != nil || cerr != nil {
				dshRemoveOwnLock(path, ownStat)
				if werr != nil {
					return nil, werr
				}
				return nil, cerr
			}
			if serr != nil {
				ownStat = nil
			}
			return sync.OnceFunc(func() { dshRemoveOwnLock(path, ownStat) }), nil
		}

		// On Windows, a lock file pending deletion can transiently return
		// permission denied; only retry permission errors when the lock
		// file itself exists or cannot be confirmed absent.
		if errors.Is(err, fs.ErrPermission) {
			if _, lerr := os.Lstat(path); errors.Is(lerr, fs.ErrNotExist) {
				return nil, err
			}
		} else if !errors.Is(err, fs.ErrExist) {
			return nil, err
		}

		fi, raw, rerr, notExist, isDir := dshReadLockInfo(path)
		if notExist {
			continue // holder released it right now
		}
		if isDir {
			return nil, fmt.Errorf("dsh profile lock %s is a directory", path)
		}
		if fi != nil {
			now := dshLockNow()
			if dshIsLockStale(fi, raw, rerr, now, localPIDs) && dshReapStaleLock(path, fi, localPIDs) {
				continue
			}
		}

		rem := time.Until(deadline)
		if rem <= 0 {
			return nil, fmt.Errorf("timed out waiting for dsh profile lock %s", path)
		}
		wait := min(backoff, rem)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
		backoff = min(backoff*2, dshLockBackoffMax)
	}
}

// dshReadLockInfo inspects path without following symlinks and, for a
// regular file, opens it to obtain an eagerly populated FileInfo (f.Stat
// populates volume/file-index on Windows, unlike os.Lstat) and its bytes.
// The file handle is closed before returning so Windows os.Remove does not
// contend with it.
func dshReadLockInfo(path string) (fi os.FileInfo, raw []byte, readErr error, notExist bool, isDir bool) {
	lfi, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil, err, true, false
		}
		return nil, nil, err, false, false
	}
	if lfi.IsDir() {
		return lfi, nil, nil, false, true
	}
	if !lfi.Mode().IsRegular() {
		return lfi, nil, errors.New("non-regular lock file"), false, false
	}
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil, err, true, false
		}
		// Unreadable regular file (e.g. chmod 0000 or Windows sharing
		// violation): fall back to lfi so mtime-based stale recovery can
		// still judge it once old enough.
		return lfi, nil, err, false, false
	}
	defer f.Close()
	sfi, serr := f.Stat()
	if serr != nil {
		sfi = lfi
	}
	if sfi.IsDir() {
		return sfi, nil, nil, false, true
	}
	if !sfi.Mode().IsRegular() {
		return sfi, nil, errors.New("non-regular lock file"), false, false
	}
	raw, rerr := io.ReadAll(io.LimitReader(f, 4096))
	return sfi, raw, rerr, false, false
}

// dshRemoveOwnLock removes path only while it still refers to the file
// created by this acquisition (ownStat).
func dshRemoveOwnLock(path string, ownStat os.FileInfo) {
	if ownStat != nil {
		cur, _, _, notExist, isDir := dshReadLockInfo(path)
		if notExist || isDir || cur == nil || !os.SameFile(ownStat, cur) {
			return
		}
		_ = os.Remove(path)
		return
	}
	_ = os.Remove(path)
}

// dshParseLockPID parses a PID written by magpie or @deepseek-ai/dsh-atomic-write:
// either a plain decimal integer or a JSON object containing a positive "pid".
func dshParseLockPID(raw []byte) (int, bool) {
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return 0, false
	}
	if pid, err := strconv.Atoi(s); err == nil {
		return pid, pid > 0
	}
	var obj struct {
		PID *int `json:"pid"`
	}
	if json.Unmarshal([]byte(s), &obj) == nil && obj.PID != nil && *obj.PID > 0 {
		return *obj.PID, true
	}
	return 0, false
}

// dshIsLockStale reports whether an existing lock file is safe to recover.
// For local PID namespaces, a lock with a known-dead PID is stale immediately
// and a lock with a known-live PID is never stale regardless of mtime. For
// non-local namespaces (such as WSL) or locks without a verifiable PID
// (empty, corrupt, unreadable, or uncheckable), staleness is judged solely
// by mtime >= dshLockStale so active guest locks and freshly created empty
// locks are never prematurely deleted.
func dshIsLockStale(fi os.FileInfo, raw []byte, readErr error, now time.Time, localPIDs bool) bool {
	if localPIDs && readErr == nil {
		if pid, ok := dshParseLockPID(raw); ok {
			alive, known := dshLockPIDAlive(pid)
			if known {
				return !alive
			}
			return now.Sub(fi.ModTime()) >= dshLockStale
		}
	}
	return now.Sub(fi.ModTime()) >= dshLockStale
}

// dshReapStaleLock removes a stale lock file under an exclusive .reap guard
// after re-opening and re-verifying file identity, mtime equality, and
// staleness, so concurrent contenders never delete a fresh lock acquired in
// between (including on Windows where os.Lstat does not eagerly populate file
// IDs).
func dshReapStaleLock(path string, fi os.FileInfo, localPIDs bool) bool {
	guard := path + ".reap"
	f, err := os.OpenFile(guard, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if gfi, serr := os.Lstat(guard); serr == nil && dshLockNow().Sub(gfi.ModTime()) >= dshLockGuardStale {
			_ = os.Remove(guard)
		}
		return false
	}
	guardStat, serr := f.Stat()
	_ = f.Close()
	if serr != nil {
		guardStat = nil
	}
	defer dshRemoveOwnLock(guard, guardStat)

	cur, curRaw, curErr, notExist, isDir := dshReadLockInfo(path)
	if notExist || isDir || cur == nil {
		return false
	}
	if !os.SameFile(fi, cur) || !cur.ModTime().Equal(fi.ModTime()) {
		return false
	}
	if !dshIsLockStale(cur, curRaw, curErr, dshLockNow(), localPIDs) {
		return false
	}
	return os.Remove(path) == nil
}
