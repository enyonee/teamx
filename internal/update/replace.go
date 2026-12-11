package update

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// ErrManaged marks a binary teamx must not replace itself: it lies outside the user's home
// directory (installed by a package manager, /usr/bin) or its directory is not writable.
var ErrManaged = errors.New("teamx cannot update this binary itself")

// Executable is the running teamx binary with symbolic links resolved; tests replace it.
var Executable = func() (string, error) {
	p, err := os.Executable()
	if err != nil {
		return "", err
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		p = r
	}
	return p, nil
}

// within reports whether p lies inside dir.
func within(dir, p string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// Writable reports (an error wrapping ErrManaged) when exe is not the user's to replace: it is
// outside the home directory, or its directory does not take a new file.
func Writable(exe string) error {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return fmt.Errorf("%w: no home directory to tell where %s belongs", ErrManaged, exe)
	}
	if r, err := filepath.EvalSymlinks(home); err == nil {
		home = r
	}
	if !within(home, exe) {
		return fmt.Errorf("%w: %s is outside your home directory (installed by a package manager or an administrator?)", ErrManaged, exe)
	}
	f, err := os.CreateTemp(filepath.Dir(exe), ".teamx-probe-*")
	if err != nil {
		return fmt.Errorf("%w: no write permission in %s", ErrManaged, filepath.Dir(exe))
	}
	name := f.Name()
	f.Close()
	_ = os.Remove(name)
	return nil
}

// CheckBinary runs a new binary's `version` and checks it names ver: a binary for another
// system or a broken download is refused before it replaces the working one. Tests replace it.
var CheckBinary = func(bin, ver string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "version").Output()
	if err != nil {
		return fmt.Errorf("the new binary does not run: %w", err)
	}
	if !strings.Contains(string(out), " "+ver+" ") {
		return fmt.Errorf("the new binary reports %q, not %s", strings.TrimSpace(string(out)), ver)
	}
	return nil
}

// Replace puts data in place of exe atomically: the new binary is written beside exe, checked
// with CheckBinary and renamed over exe, so exe is at every moment either the old or the new
// binary. On Windows a running .exe cannot be overwritten but can be renamed: exe moves to
// exe.old-<time> first (CleanOld removes it on a later run) and comes back if the swap fails.
func Replace(exe string, data []byte, ver, goos string) error {
	dir := filepath.Dir(exe)
	mode := os.FileMode(0o755)
	if st, err := os.Stat(exe); err == nil {
		mode = st.Mode().Perm() | 0o100
	}
	f, err := os.CreateTemp(dir, ".teamx-new-*")
	if err != nil {
		return fmt.Errorf("write the new binary: %w", err)
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := f.Write(data); err != nil {
		f.Close()
		return fmt.Errorf("write the new binary: %w", err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("write the new binary: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("write the new binary: %w", err)
	}
	if err := os.Chmod(tmp, mode); err != nil {
		return err
	}
	if goos == "windows" && !strings.HasSuffix(strings.ToLower(tmp), ".exe") {
		// Windows runs only files with an executable extension
		if err := os.Rename(tmp, tmp+".exe"); err != nil {
			return err
		}
		tmp += ".exe"
	}
	if err := CheckBinary(tmp, ver); err != nil {
		return err
	}
	if goos != "windows" {
		if err := os.Rename(tmp, exe); err != nil {
			return fmt.Errorf("replace %s: %w", exe, err)
		}
		ok = true
		return nil
	}
	old := fmt.Sprintf("%s.old-%s", exe, time.Now().UTC().Format("20060102150405.000000000"))
	if err := os.Rename(exe, old); err != nil {
		return fmt.Errorf("move the running %s aside: %w", exe, err)
	}
	if err := os.Rename(tmp, exe); err != nil {
		if rerr := os.Rename(old, exe); rerr != nil {
			return fmt.Errorf("replace %s: %w; the old binary stays at %s (%v)", exe, err, old, rerr)
		}
		return fmt.Errorf("replace %s: %w", exe, err)
	}
	ok = true
	return nil
}

// CleanOld removes what earlier updates left beside exe: renamed old binaries (exe.old-*, also
// install.ps1's) once nothing runs them any more, and new binaries an interrupted update did
// not finish. A file still in use stays for a later run.
func CleanOld(exe string) {
	dir := filepath.Dir(exe)
	old, _ := filepath.Glob(filepath.Join(dir, filepath.Base(exe)+".old-*"))
	stale, _ := filepath.Glob(filepath.Join(dir, ".teamx-new-*"))
	for _, p := range old {
		_ = os.Remove(p)
	}
	for _, p := range stale {
		// another update may be writing one right now
		if st, err := os.Stat(p); err == nil && time.Since(st.ModTime()) > time.Hour {
			_ = os.Remove(p)
		}
	}
}
