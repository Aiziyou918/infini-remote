//go:build darwin && cgo

package gui

/*
#include <stdlib.h>
int ir_open_browser_url(const char *value);
*/
import "C"

import (
	"unsafe"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

func (b *darwinBackend) openBrowserURL(value string, checkLease func() error) error {
	link := C.CString(value)
	defer C.free(unsafe.Pointer(link))
	if err := macInputGuard(checkLease); err != nil {
		return err
	}
	switch C.ir_open_browser_url(link) {
	case 1:
		return nil
	case 0:
		return protocol.StaleGUIRefError("macOS could not verify the desktop or HTTP(S) URL before navigation", nil)
	default:
		return protocol.OutcomeUnknownError("macOS did not confirm default browser navigation", nil)
	}
}
