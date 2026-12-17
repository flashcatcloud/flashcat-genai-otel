//go:build !unix

package main

// privateDir is false where there is no sandboxed state directory.
func privateDir(string) bool { return false }
