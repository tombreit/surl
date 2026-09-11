//go:build !unix

package main

// restrictFileMode does nothing where there is no umask: file permissions
// there are the operator's to set.
func restrictFileMode() {}
