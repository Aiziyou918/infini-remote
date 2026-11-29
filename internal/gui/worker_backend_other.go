//go:build !windows && (!darwin || !cgo)

package gui

func NewPlatformBackend() Backend {
	return &stubBackend{}
}
