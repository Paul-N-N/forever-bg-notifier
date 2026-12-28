//go:build !windows

package main

import "errors"

// Only Windows has the window; elsewhere the program stays in the terminal.
func wantsWindow(window, tray bool) bool { return false }

func runApp(*app) error { return errors.New("the window is only available on Windows") }
