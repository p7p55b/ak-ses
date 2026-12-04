//go:build windows

package main

import (
	"syscall"
	"unsafe"
)

var (
	user32           = syscall.NewLazyDLL("user32.dll")
	procSetCursorPos = user32.NewProc("SetCursorPos")
	procSendInput    = user32.NewProc("SendInput")
)

const (
	inputMouse    = 0
	inputKeyboard = 1

	mouseEventfLeftDown   = 0x0002
	mouseEventfLeftUp     = 0x0004
	mouseEventfRightDown  = 0x0008
	mouseEventfRightUp    = 0x0010
	mouseEventfMiddleDown = 0x0020
	mouseEventfMiddleUp   = 0x0040
	mouseEventfWheel      = 0x0800

	keyEventfKeyDown = 0x0000
	keyEventfKeyUp   = 0x0002
	keyEventfUnicode = 0x0004
)

type mouseInput struct {
	Dx          int32
	Dy          int32
	MouseData   uint32
	DwFlags     uint32
	Time        uint32
	DwExtraInfo uintptr
}

type keybdInput struct {
	WVk         uint16
	WScan       uint16
	DwFlags     uint32
	Time        uint32
	DwExtraInfo uintptr
}

type mouseInputRecord struct {
	Type uint32
	Mi   mouseInput
}

type keybdInputRecord struct {
	Type uint32
	Ki   keybdInput
	_pad [unsafe.Sizeof(mouseInput{}) - unsafe.Sizeof(keybdInput{})]byte
}

func MoveMouse(x, y int) {
	procSetCursorPos.Call(uintptr(x), uintptr(y))
}

func MouseButton(button string, down bool) {
	var flag uint32
	switch button {
	case "left":
		if down {
			flag = mouseEventfLeftDown
		} else {
			flag = mouseEventfLeftUp
		}
	case "right":
		if down {
			flag = mouseEventfRightDown
		} else {
			flag = mouseEventfRightUp
		}
	case "middle":
		if down {
			flag = mouseEventfMiddleDown
		} else {
			flag = mouseEventfMiddleUp
		}
	}
	if flag == 0 {
		return
	}
	in := mouseInputRecord{
		Type: inputMouse,
		Mi: mouseInput{
			DwFlags: flag,
		},
	}
	procSendInput.Call(
		1,
		uintptr(unsafe.Pointer(&in)),
		unsafe.Sizeof(in),
	)
}

func MouseScroll(delta int) {
	in := mouseInputRecord{
		Type: inputMouse,
		Mi: mouseInput{
			MouseData: uint32(int32(delta)),
			DwFlags:   mouseEventfWheel,
		},
	}
	procSendInput.Call(
		1,
		uintptr(unsafe.Pointer(&in)),
		unsafe.Sizeof(in),
	)
}

func KeyInput(vkCode uint16, down bool) {
	var flags uint32 = keyEventfKeyDown
	if !down {
		flags = keyEventfKeyUp
	}
	in := keybdInputRecord{
		Type: inputKeyboard,
		Ki: keybdInput{
			WVk:     vkCode,
			DwFlags: flags,
		},
	}
	procSendInput.Call(
		1,
		uintptr(unsafe.Pointer(&in)),
		unsafe.Sizeof(in),
	)
}

func SendUnicodeChar(char rune) {
	var inputs [2]keybdInputRecord

	inputs[0].Type = inputKeyboard
	inputs[0].Ki = keybdInput{
		WVk:     0,
		WScan:   uint16(char),
		DwFlags: keyEventfUnicode,
	}

	inputs[1].Type = inputKeyboard
	inputs[1].Ki = keybdInput{
		WVk:     0,
		WScan:   uint16(char),
		DwFlags: keyEventfUnicode | keyEventfKeyUp,
	}

	procSendInput.Call(
		uintptr(len(inputs)),
		uintptr(unsafe.Pointer(&inputs[0])),
		unsafe.Sizeof(inputs[0]),
	)
}
