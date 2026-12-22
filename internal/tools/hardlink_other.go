//go:build !unix && !windows

package tools

import "os"

// Without a link count to read, refuse the file rather than read a hard link.
func singleLink(*os.File, os.FileInfo) bool { return false }
