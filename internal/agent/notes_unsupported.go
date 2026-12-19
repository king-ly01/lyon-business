//go:build !unix && !windows

package agent

import "os"

// Do not load or append to an existing file if we cannot check its link count.
func singleNoteLink(*os.File, os.FileInfo) bool { return false }
