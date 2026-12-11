//go:build !linux

package main

import "io/fs"

// statOf reads what a capture compares. Off Linux there is no change time to
// read, so the modification time stands in for it; sandboxes run on Linux and
// this exists so the server builds for local development elsewhere.
func statOf(info fs.FileInfo) fileState {
	mtime := info.ModTime().UnixNano()
	return fileState{mode: info.Mode(), size: info.Size(), mtime: mtime, ctime: mtime}
}

// linksOf is Linux-only: off Linux there is no tracker to need it.
func linksOf(fs.FileInfo) (id inode, nlink uint64) { return inode{}, 1 }
