//go:build !unix

package sshsign

import "os"

// fileOwnerUID returns no owner on a platform that has no unix uids.
func fileOwnerUID(os.FileInfo) (uint32, bool) { return 0, false }
