//go:build !windows

package main

func dropBackupPrivileges() error { return nil }
