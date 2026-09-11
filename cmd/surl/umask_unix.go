//go:build unix

package main

import "syscall"

// restrictFileMode makes everything this process creates private to the
// account it runs as.
//
// The database with its -wal and -shm files, the nightly snapshots and the CSV
// exports all hold password hashes or the names and addresses of the people
// who made links. SQLite and os.Create would otherwise leave them readable by
// every account on the host.
func restrictFileMode() { syscall.Umask(0o077) }
