//go:build !linux

package main

// repokeep ships for Linux. Other systems are for development only and take no lock.
func lockFile(string) error { return nil }
