//go:build unix

package main

import (
	"os"
	"syscall"
)

// privateDir reports whether dir is a directory, not a symlink, that this
// user owns and no one else can open.
func privateDir(dir string) bool {
	fi, err := os.Lstat(dir)
	if err != nil || !fi.IsDir() || fi.Mode().Perm()&0o077 != 0 {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}
