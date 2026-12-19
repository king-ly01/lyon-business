//go:build !linux

package tools

func trackSessionTemp(tempKey, ownedTemp) func() { return nil }
