//go:build !windows

package main

import "os"

// makeSparse does nothing: the files are always sparse on Linux.
func makeSparse(*os.File) {}
