//go:build windows

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"unsafe"
)

var (
	kernel32                = syscall.NewLazyDLL("kernel32.dll")
	shell32                 = syscall.NewLazyDLL("shell32.dll")
	procGetModuleHandleW    = kernel32.NewProc("GetModuleHandleW")
	procRegisterClassExW    = user32.NewProc("RegisterClassExW")
	procCreateWindowExW     = user32.NewProc("CreateWindowExW")
	procDefWindowProcW      = user32.NewProc("DefWindowProcW")
	procGetMessageW         = user32.NewProc("GetMessageW")
	procTranslateMessage    = user32.NewProc("TranslateMessage")
	procDispatchMessageW    = user32.NewProc("DispatchMessageW")
	procPostQuitMessage     = user32.NewProc("PostQuitMessage")
	procPostMessageW        = user32.NewProc("PostMessageW")
	procDestroyWindow       = user32.NewProc("DestroyWindow")
	procFindWindowW         = user32.NewProc("FindWindowW")
	procLoadIconW           = user32.NewProc("LoadIconW")
	procLoadImageW          = user32.NewProc("LoadImageW")
	procCreatePopupMenu     = user32.NewProc("CreatePopupMenu")
	procAppendMenuW         = user32.NewProc("AppendMenuW")
	procTrackPopupMenu      = user32.NewProc("TrackPopupMenu")
	procDestroyMenu         = user32.NewProc("DestroyMenu")
	procGetCursorPos        = user32.NewProc("GetCursorPos")
	procSetForegroundWindow = user32.NewProc("SetForegroundWindow")
	procMessageBoxW         = user32.NewProc("MessageBoxW")
	procShellNotifyIconW    = shell32.NewProc("Shell_NotifyIconW")
)

const (
	trayWindowClass = "AKSES_TRAY_WND"

	wmApp           = 0x8000
	wmTrayIcon      = wmApp + 1
	wmExternalQuit  = wmApp + 2
	wmDestroy       = 0x0002
	wmCommand       = 0x0111
	wmRButtonUp     = 0x0205
	wmLButtonDblClk = 0x0203

	nimAdd     = 0x00000000
	nimModify  = 0x00000001
	nimDelete  = 0x00000002
	nifMessage = 0x00000001
	nifIcon    = 0x00000002
	nifTip     = 0x00000004
	nifInfo    = 0x00000010

	niifNone    = 0x00000000
	niifInfo    = 0x00000001
	niifWarning = 0x00000002

	idiApplication = 32512
	imageIcon      = 1
	lrDefaultSize  = 0x00000040
	lrShared       = 0x00008000

	mfString       = 0x00000000
	mfGrayed       = 0x00000001
	mfChecked      = 0x00000008
	mfSeparator    = 0x00000800
	tpmBottomAlign = 0x0020
	tpmLeftAlign   = 0x0000
	tpmRightButton = 0x0002

	mbYesNo         = 0x00000004
	mbIconQuestion  = 0x00000020
	mbIconInfo      = 0x00000040
	mbSetForeground = 0x00010000
	mbTopmost       = 0x00040000
	idYes           = 6

	menuIDStatus        = 1001
	menuIDTogglePause   = 1002
	menuIDToggleStartup = 1003
	menuIDUninstall     = 1004
	menuIDQuit          = 1005
)

type wndClassEx struct {
	cbSize        uint32
	style         uint32
	lpfnWndProc   uintptr
	cbClsExtra    int32
	cbWndExtra    int32
	hInstance     uintptr
	hIcon         uintptr
	hCursor       uintptr
	hbrBackground uintptr
	lpszMenuName  *uint16
	lpszClassName *uint16
	hIconSm       uintptr
}

type point struct {
	x, y int32
}

type msg struct {
	hwnd    uintptr
	message uint32
	wParam  uintptr
	lParam  uintptr
	time    uint32
	pt      point
}

type guid struct {
	data1 uint32
	data2 uint16
	data3 uint16
	data4 [8]byte
}

// notifyIconData correspond a NOTIFYICONDATAW (V4) pour prendre en charge les notifications NIF_INFO.
type notifyIconData struct {
	cbSize            uint32
	hWnd              uintptr
	uID               uint32
	uFlags            uint32
	uCallbackMessage  uint32
	hIcon             uintptr
	szTip             [128]uint16
	dwState           uint32
	dwStateMask       uint32
	szInfo            [256]uint16
	uTimeoutOrVersion uint32
	szInfoTitle       [64]uint16
	dwInfoFlags       uint32
	guidItem          guid
	hBalloonIcon      uintptr
}

var (
	trayMu         sync.Mutex
	trayHwnd       uintptr
	trayIconHandle uintptr
	trayServerHost string
)

func utf16Copy(dst []uint16, s string) {
	u, err := syscall.UTF16FromString(s)
	if err != nil {
		return
	}
	n := copy(dst, u)
	if n >= len(dst) {
		dst[len(dst)-1] = 0
	}
}

func stopRunningAgent() bool {
	hwnd, _, _ := procFindWindowW.Call(uintptr(unsafe.Pointer(syscall.StringToUTF16Ptr(trayWindowClass))), 0)
	if hwnd == 0 {
		return false
	}
	procPostMessageW.Call(hwnd, wmExternalQuit, 0, 0)
	return true
}

func askSessionConsent(serverHost string) bool {
	title := "AK-SES Remote Support - Demande d'assistance"
	body := fmt.Sprintf(
		"Un technicien (%s) souhaite ouvrir une session d'assistance a distance sur votre ecran.\n\nAutoriser l'acces a votre ecran, clavier et souris ?",
		serverHost,
	)
	ret, _, _ := procMessageBoxW.Call(
		0,
		uintptr(unsafe.Pointer(syscall.StringToUTF16Ptr(body))),
		uintptr(unsafe.Pointer(syscall.StringToUTF16Ptr(title))),
		mbYesNo|mbIconQuestion|mbTopmost|mbSetForeground,
	)
	return ret == idYes
}

func showTrayNotification(title, body string, infoFlags uint32) {
	trayMu.Lock()
	hwnd := trayHwnd
	hIcon := trayIconHandle
	trayMu.Unlock()
	if hwnd == 0 {
		return
	}

	var nid notifyIconData
	nid.cbSize = uint32(unsafe.Sizeof(nid))
	nid.hWnd = hwnd
	nid.uID = 1
	nid.uFlags = nifInfo | nifIcon
	nid.hIcon = hIcon
	nid.dwInfoFlags = infoFlags
	utf16Copy(nid.szInfoTitle[:], title)
	utf16Copy(nid.szInfo[:], body)

	procShellNotifyIconW.Call(nimModify, uintptr(unsafe.Pointer(&nid)))
}

func updateTrayTooltip(connected bool, serverHost string) {
	trayMu.Lock()
	hwnd := trayHwnd
	hIcon := trayIconHandle
	trayMu.Unlock()
	if hwnd == 0 {
		return
	}

	var status string
	switch {
	case userPaused.Load():
		status = "Acces suspendu"
	case isSessionActive.Load():
		status = "SESSION ACTIVE"
	case connected:
		status = "Connecte"
	default:
		status = "Deconnecte"
	}
	tip := fmt.Sprintf("AK-SES Support (%s) - %s", status, serverHost)

	var nid notifyIconData
	nid.cbSize = uint32(unsafe.Sizeof(nid))
	nid.hWnd = hwnd
	nid.uID = 1
	nid.uFlags = nifTip | nifIcon
	nid.hIcon = hIcon
	utf16Copy(nid.szTip[:], tip)

	procShellNotifyIconW.Call(nimModify, uintptr(unsafe.Pointer(&nid)))
}

func showTrayMenu(hwnd uintptr) {
	hMenu, _, _ := procCreatePopupMenu.Call()
	if hMenu == 0 {
		return
	}
	defer procDestroyMenu.Call(hMenu)

	statusTxt := "AK-SES : En attente de connexion..."
	if userPaused.Load() {
		statusTxt = "AK-SES : Acces distant suspendu"
	} else if isSessionActive.Load() {
		statusTxt = fmt.Sprintf("AK-SES : SESSION ACTIVE (%s)", trayServerHost)
	} else if isConnected.Load() {
		statusTxt = fmt.Sprintf("AK-SES : Pret (%s)", trayServerHost)
	}
	procAppendMenuW.Call(hMenu, mfString|mfGrayed, menuIDStatus, uintptr(unsafe.Pointer(syscall.StringToUTF16Ptr(statusTxt))))
	procAppendMenuW.Call(hMenu, mfSeparator, 0, 0)

	pauseFlags := uintptr(mfString)
	if userPaused.Load() {
		pauseFlags |= mfChecked
	}
	procAppendMenuW.Call(hMenu, pauseFlags, menuIDTogglePause, uintptr(unsafe.Pointer(syscall.StringToUTF16Ptr("Suspendre l'acces distant"))))

	startupFlags := uintptr(mfString)
	if isStartupEnabled() {
		startupFlags |= mfChecked
	}
	procAppendMenuW.Call(hMenu, startupFlags, menuIDToggleStartup, uintptr(unsafe.Pointer(syscall.StringToUTF16Ptr("Demarrer avec Windows"))))
	procAppendMenuW.Call(hMenu, mfSeparator, 0, 0)
	procAppendMenuW.Call(hMenu, mfString, menuIDUninstall, uintptr(unsafe.Pointer(syscall.StringToUTF16Ptr("Desinstaller AK-SES..."))))
	procAppendMenuW.Call(hMenu, mfString, menuIDQuit, uintptr(unsafe.Pointer(syscall.StringToUTF16Ptr("Quitter AK-SES"))))

	var pt point
	procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	procSetForegroundWindow.Call(hwnd)
	procTrackPopupMenu.Call(hMenu, tpmLeftAlign|tpmBottomAlign|tpmRightButton, uintptr(pt.x), uintptr(pt.y), 0, hwnd, 0)
	procPostMessageW.Call(hwnd, 0, 0, 0)
}

func trayWndProc(hwnd uintptr, message uint32, wParam, lParam uintptr) uintptr {
	switch message {
	case wmTrayIcon:
		if lParam == wmRButtonUp || lParam == wmLButtonDblClk {
			showTrayMenu(hwnd)
		}
		return 0
	case wmExternalQuit:
		requestQuit()
		procDestroyWindow.Call(hwnd)
		return 0
	case wmCommand:
		cmdID := wParam & 0xFFFF
		switch cmdID {
		case menuIDTogglePause:
			paused := !userPaused.Load()
			userPaused.Store(paused)
			if paused {
				setStreamingState(false, 0)
				isSessionActive.Store(false)
				showTrayNotification("AK-SES Remote Support", "L'acces distant est suspendu. Aucune prise de controle n'est possible.", niifWarning)
			} else {
				showTrayNotification("AK-SES Remote Support", "L'acces distant est de nouveau autorise.", niifInfo)
			}
			updateTrayTooltip(isConnected.Load(), trayServerHost)
		case menuIDToggleStartup:
			if isStartupEnabled() {
				_ = setStartupEnabled(false, "", "")
			} else if exePath, err := os.Executable(); err == nil {
				_ = setStartupEnabled(true, exePath, trayServerHost)
			}
		case menuIDUninstall:
			ret, _, _ := procMessageBoxW.Call(
				hwnd,
				uintptr(unsafe.Pointer(syscall.StringToUTF16Ptr("Voulez-vous desinstaller AK-SES Remote Support et retirer le demarrage automatique ?"))),
				uintptr(unsafe.Pointer(syscall.StringToUTF16Ptr("Desinstaller AK-SES"))),
				mbYesNo|mbIconQuestion|mbSetForeground,
			)
			if ret == idYes {
				_ = setStartupEnabled(false, "", "")
				unregisterUninstallEntry()
				if destPath, err := getPerUserInstallPath(); err == nil {
					_ = os.Remove(destPath + ".old")
					_ = os.Remove(filepath.Join(filepath.Dir(destPath), configFileName))
				}
				requestQuit()
				procDestroyWindow.Call(hwnd)
			}
		case menuIDQuit:
			requestQuit()
			procDestroyWindow.Call(hwnd)
		}
		return 0
	case wmDestroy:
		var nid notifyIconData
		nid.cbSize = uint32(unsafe.Sizeof(nid))
		nid.hWnd = hwnd
		nid.uID = 1
		procShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&nid)))
		procPostQuitMessage.Call(0)
		return 0
	}
	ret, _, _ := procDefWindowProcW.Call(hwnd, uintptr(message), wParam, lParam)
	return ret
}

func loadTrayIcon(hInst uintptr) uintptr {
	// Charge l'icone embarquee via le fichier .syso (ressource ID 1) si presente
	if hIcon, _, _ := procLoadImageW.Call(hInst, 1, imageIcon, 0, 0, lrDefaultSize|lrShared); hIcon != 0 {
		return hIcon
	}
	hIcon, _, _ := procLoadIconW.Call(0, idiApplication)
	return hIcon
}

func runTray(serverHost string) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	trayServerHost = serverHost
	hInst, _, _ := procGetModuleHandleW.Call(0)
	hIcon := loadTrayIcon(hInst)

	className := syscall.StringToUTF16Ptr(trayWindowClass)
	wc := wndClassEx{
		cbSize:        uint32(unsafe.Sizeof(wndClassEx{})),
		lpfnWndProc:   syscall.NewCallback(trayWndProc),
		hInstance:     hInst,
		hIcon:         hIcon,
		lpszClassName: className,
	}
	procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))

	hwnd, _, _ := procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(syscall.StringToUTF16Ptr("AK-SES Remote Support"))),
		0,
		0, 0, 0, 0,
		0, 0, hInst, 0,
	)
	if hwnd == 0 {
		<-quitCh
		return
	}

	trayMu.Lock()
	trayHwnd = hwnd
	trayIconHandle = hIcon
	trayMu.Unlock()

	var nid notifyIconData
	nid.cbSize = uint32(unsafe.Sizeof(nid))
	nid.hWnd = hwnd
	nid.uID = 1
	nid.uFlags = nifMessage | nifIcon | nifTip
	nid.uCallbackMessage = wmTrayIcon
	nid.hIcon = hIcon
	utf16Copy(nid.szTip[:], fmt.Sprintf("AK-SES Support (Connexion...) - %s", serverHost))
	procShellNotifyIconW.Call(nimAdd, uintptr(unsafe.Pointer(&nid)))

	go func() {
		<-quitCh
		procPostMessageW.Call(hwnd, wmDestroy, 0, 0)
	}()

	var m msg
	for {
		ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
}
