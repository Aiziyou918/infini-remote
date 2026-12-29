//go:build !darwin || !cgo

package gui

import "errors"

const nativeDarwinDesktop = false

func (*Worker) markActionWindow(*StoredSnapshot, int, int, bool) {}

func SetMacDesktopMode(string) error {
	return errors.New("the native macOS GUI worker requires a macOS build with CGO enabled")
}
