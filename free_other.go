//go:build !linux && !windows

package main

import "errors"

func freeSpace(string) (int64, error) { return 0, errors.New("not known on this system") }
