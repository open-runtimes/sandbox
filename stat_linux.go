//go:build linux

package main

import (
	"io/fs"
	"syscall"
)

// statOf reads what a capture compares: a path differs from the image when
// any of these moved. The change time catches what the modification time
// cannot, because it cannot be set back by a program (chmod, a rename over,
// touch -d all advance it).
func statOf(info fs.FileInfo) fileState {
	e := fileState{mode: info.Mode(), size: info.Size(), mtime: info.ModTime().UnixNano()}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		e.ctime = st.Ctim.Nano()
		e.uid, e.gid = st.Uid, st.Gid
	}
	return e
}
