package main

import (
	"os"
	"syscall"
)

const fsctlSetSparse = 0x900c4 // FSCTL_SET_SPARSE

// makeSparse lets the workers write the pieces of a file in any order. Otherwise, NTFS first fills all space before a
// piece with zeros: this blocks the workers, and writes the file almost twice. A disk that has no sparse files, such as
// one with exFAT, refuses it, and is only slower.
func makeSparse(f *os.File) {
	var n uint32
	syscall.DeviceIoControl(syscall.Handle(f.Fd()), fsctlSetSparse, nil, 0, nil, 0, &n, nil)
}
