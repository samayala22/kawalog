// Header of a UGRID file.
package main

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// gridCounts reads the numbers of nodes and volume cells. The header is 7 integers: nnodes, ntria, nquad, ntet, npyr,
// nprs, nhex. The size of the file is compared with them, which catches a truncated file or a wrong suffix.
func gridCounts(path string) (nnodes, ncells int64, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, 0, err
	}
	var n [7]int32
	bytesPerReal, bytesPerInteger := int64(8), int64(4)
	switch {
	case strings.HasSuffix(path, ".lb8.ugrid"):
		err = binary.Read(f, binary.LittleEndian, &n)
	case strings.HasSuffix(path, ".b8.ugrid"):
		err = binary.Read(f, binary.BigEndian, &n)
	default: // text: at least a digit and a separator per number
		bytesPerReal, bytesPerInteger = 2, 2
		_, err = fmt.Fscan(bufio.NewReader(f), &n[0], &n[1], &n[2], &n[3], &n[4], &n[5], &n[6])
	}
	if err != nil {
		return 0, 0, fmt.Errorf("%s: no UGRID header: %w", path, err)
	}
	integers := int64(7)
	for i, perElement := range [7]int64{0, 4, 5, 4, 5, 6, 8} { // nodes, and a tag for the faces
		if n[i] < 0 {
			return 0, 0, fmt.Errorf("%s: negative number in the UGRID header", path)
		}
		integers += perElement * int64(n[i])
	}
	if n[0] == 0 || info.Size() < integers*bytesPerInteger+3*int64(n[0])*bytesPerReal-1 {
		return 0, 0, fmt.Errorf("%s: the size of the file does not match its UGRID header", path)
	}
	ncells = int64(n[3]) + int64(n[4]) + int64(n[5]) + int64(n[6])
	return int64(n[0]), ncells, nil
}

// defaultBCFile returns <stem>.mapbc next to a .ugrid file, or "" for other formats.
func defaultBCFile(path string) string {
	if !strings.HasSuffix(path, ".ugrid") {
		return ""
	}
	stem, _, _ := strings.Cut(filepath.Base(path), ".")
	return filepath.Join(filepath.Dir(path), stem+".mapbc")
}
