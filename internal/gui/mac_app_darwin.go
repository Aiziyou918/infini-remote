//go:build darwin && cgo

package gui

/*
#include <stdlib.h>
#include "mac_app_darwin.h"
*/
import "C"

import (
	"context"
	"errors"
	"fmt"
	"os"
	"unsafe"

	"github.com/infini-remote/infini-remote/internal/platform"
)

func IsMacApp() bool { return C.ir_is_mac_app() != 0 }

func ShowMacAppError(err error) {
	msg := C.CString(err.Error())
	defer C.free(unsafe.Pointer(msg))
	C.ir_mac_app_error(msg)
}

// StartRegisteredMacApp wakes only this bundle's own on-demand worker.
// Finder must never rewrite a registration, change modes or restart a live
// worker. With no registration the caller can run a temporary isolated worker.
func StartRegisteredMacApp(ctx context.Context, stateDir string) (bool, error) {
	path := macWorkerPlist(stateDir)
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	registered, err := registeredMacWorkerExecutable(ctx, path)
	if err != nil {
		return false, err
	}
	executable, err := macWorkerExecutable()
	if err != nil {
		return false, err
	}
	if registered != executable {
		return false, fmt.Errorf("此账户已登记其他桌面程序。请先确认原有配置，或使用已登记的程序。\n%s", registered)
	}
	ep, err := platform.GUIWorkerEndpoint(stateDir)
	if err != nil {
		return false, err
	}
	domain, label := macWorkerService(ep)
	target := domain + "/" + label
	if macLaunchctl(ctx, "print", target) != nil {
		if err := bootstrapMacWorker(ctx, domain, target, path); err != nil {
			return false, err
		}
	}
	return true, macLaunchctl(ctx, "kickstart", target)
}
