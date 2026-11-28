//go:build windows

package gui

import (
	"runtime"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	combaseDLL                 = windows.NewLazySystemDLL("combase.dll")
	procRoInitialize           = combaseDLL.NewProc("RoInitialize")
	procRoUninitialize         = combaseDLL.NewProc("RoUninitialize")
	procRoGetActivationFactory = combaseDLL.NewProc("RoGetActivationFactory")
	procWindowsCreateString    = combaseDLL.NewProc("WindowsCreateString")
	procWindowsDeleteString    = combaseDLL.NewProc("WindowsDeleteString")

	mediaSessionManagerStatics = windows.GUID{Data1: 0x2050c4ee, Data2: 0x11a0, Data3: 0x57de, Data4: [8]byte{0xae, 0xd7, 0xc9, 0x7c, 0x70, 0x33, 0x82, 0x45}}
	asyncInfoIID               = windows.GUID{Data1: 0x36, Data4: [8]byte{0xc0, 0, 0, 0, 0, 0, 0, 0x46}}
)

// Windows exposes playback state for applications that publish media sessions.
// Only playback state and type are read; no media properties or content are used.
func foregroundVideoPlaying() bool {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if hr, _, _ := procRoInitialize.Call(1); uiaFailed(hr) { // RO_INIT_MULTITHREADED
		return false
	}
	defer procRoUninitialize.Call()

	class, _ := windows.UTF16FromString("Windows.Media.Control.GlobalSystemMediaTransportControlsSessionManager")
	var className uintptr
	if hr, _, _ := procWindowsCreateString.Call(uintptr(unsafe.Pointer(&class[0])), uintptr(len(class)-1), uintptr(unsafe.Pointer(&className))); uiaFailed(hr) {
		return false
	}
	defer procWindowsDeleteString.Call(className)
	var factory *uiaObject
	if hr, _, _ := procRoGetActivationFactory.Call(className, uintptr(unsafe.Pointer(&mediaSessionManagerStatics)), uintptr(unsafe.Pointer(&factory))); uiaFailed(hr) || factory == nil {
		return false
	}
	defer factory.call(comRelease)
	const requestAsync = 6
	var op *uiaObject
	if uiaFailed(factory.call(requestAsync, uintptr(unsafe.Pointer(&op)))) || op == nil {
		return false
	}
	defer op.call(comRelease)
	manager := requestedMediaManager(op)
	if manager == nil {
		return false
	}
	defer manager.call(comRelease)
	const getSessions = 7
	var sessions *uiaObject
	if uiaFailed(manager.call(getSessions, uintptr(unsafe.Pointer(&sessions)))) || sessions == nil {
		return false
	}
	defer sessions.call(comRelease)
	const getAt, getSize = 6, 7
	var count uint32
	if uiaFailed(sessions.call(getSize, uintptr(unsafe.Pointer(&count)))) {
		return false
	}
	for i := uint32(0); i < count; i++ {
		var session *uiaObject
		if uiaFailed(sessions.call(getAt, uintptr(i), uintptr(unsafe.Pointer(&session)))) || session == nil {
			continue
		}
		video := mediaSessionIsPlayingVideo(session)
		session.call(comRelease)
		if video {
			return true
		}
	}
	return false
}

func requestedMediaManager(operation *uiaObject) *uiaObject {
	const queryInterface, getStatus, getResults = 0, 7, 8
	var async *uiaObject
	if uiaFailed(operation.call(queryInterface, uintptr(unsafe.Pointer(&asyncInfoIID)), uintptr(unsafe.Pointer(&async)))) || async == nil {
		return nil
	}
	defer async.call(comRelease)
	deadline := time.Now().Add(120 * time.Millisecond)
	for time.Now().Before(deadline) {
		var state uint32
		if uiaFailed(async.call(getStatus, uintptr(unsafe.Pointer(&state)))) {
			return nil
		}
		switch state {
		case 1: // Completed
			var manager *uiaObject
			if !uiaFailed(operation.call(getResults, uintptr(unsafe.Pointer(&manager)))) {
				return manager
			}
			return nil
		case 0: // Started
			time.Sleep(5 * time.Millisecond)
		default:
			return nil
		}
	}
	return nil
}

func mediaSessionIsPlayingVideo(session *uiaObject) bool {
	const getPlaybackInfo, getPlaybackStatus, getPlaybackType, getValue = 9, 7, 8, 6
	const playing, video = 4, 2
	var playback *uiaObject
	if uiaFailed(session.call(getPlaybackInfo, uintptr(unsafe.Pointer(&playback)))) || playback == nil {
		return false
	}
	defer playback.call(comRelease)
	var state uint32
	if uiaFailed(playback.call(getPlaybackStatus, uintptr(unsafe.Pointer(&state)))) || state != playing {
		return false
	}
	var mediaType *uiaObject
	if uiaFailed(playback.call(getPlaybackType, uintptr(unsafe.Pointer(&mediaType)))) || mediaType == nil {
		return false
	}
	defer mediaType.call(comRelease)
	var value uint32
	return !uiaFailed(mediaType.call(getValue, uintptr(unsafe.Pointer(&value)))) && value == video
}
