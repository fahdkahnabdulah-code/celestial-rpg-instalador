//go:build windows

package main

import (
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"unsafe"
)

// Selector de carpetas nativo de Windows (SHBrowseForFolder). No usa PowerShell.
// Si algo falla al llamarlo, se recurre al método antiguo (PowerShell, sin saltarse ninguna política).
func browseFolder(start string) (string, error) {
	if p, ok, cancelled := browseNative(start); ok {
		return p, nil
	} else if cancelled {
		return "", nil
	}
	return browsePowerShell(start)
}

func browseNative(start string) (path string, ok bool, cancelled bool) {
	defer func() {
		if r := recover(); r != nil {
			path, ok, cancelled = "", false, false
		}
	}()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	ole := syscall.NewLazyDLL("ole32.dll")
	sh := syscall.NewLazyDLL("shell32.dll")
	procOle := ole.NewProc("OleInitialize")
	procUninit := ole.NewProc("OleUninitialize")
	procFree := ole.NewProc("CoTaskMemFree")
	procBrowse := sh.NewProc("SHBrowseForFolderW")
	procPath := sh.NewProc("SHGetPathFromIDListW")
	if procBrowse.Find() != nil || procPath.Find() != nil || procOle.Find() != nil {
		return "", false, false
	}
	hr, _, _ := procOle.Call(0)
	if int32(hr) >= 0 { // S_OK o S_FALSE: hay que equilibrar con OleUninitialize
		defer procUninit.Call()
	}
	title, _ := syscall.UTF16PtrFromString("Elige tu carpeta de Minecraft (normalmente .minecraft)")
	var startPtr *uint16
	if start != "" {
		if fi, err := os.Stat(start); err == nil && fi.IsDir() {
			startPtr, _ = syscall.UTF16PtrFromString(start)
		}
	}
	display := make([]uint16, 260)
	type browseInfo struct {
		Owner    uintptr
		Root     uintptr
		Display  *uint16
		Title    *uint16
		Flags    uint32
		Callback uintptr
		LParam   uintptr
		Image    int32
	}
	bi := browseInfo{Display: &display[0], Title: title, Flags: 0x1 | 0x40} // BIF_RETURNONLYFSDIRS | BIF_NEWDIALOGSTYLE
	if startPtr != nil {
		bi.LParam = uintptr(unsafe.Pointer(startPtr))
	}
	user := syscall.NewLazyDLL("user32.dll")
	bi.Callback = syscall.NewCallback(func(hwnd uintptr, msg uint32, lparam, data uintptr) uintptr {
		if msg == 1 { // BFFM_INITIALIZED
			// que el diálogo salga por encima del navegador
			user.NewProc("SetWindowPos").Call(hwnd, ^uintptr(0), 0, 0, 0, 0, 0x3) // HWND_TOPMOST, SWP_NOMOVE|SWP_NOSIZE
			user.NewProc("SetForegroundWindow").Call(hwnd)
			if data != 0 {
				user.NewProc("SendMessageW").Call(hwnd, 0x467, 1, data) // BFFM_SETSELECTIONW
			}
		}
		return 0
	})
	pidl, _, _ := procBrowse.Call(uintptr(unsafe.Pointer(&bi)))
	runtime.KeepAlive(startPtr)
	runtime.KeepAlive(display)
	if pidl == 0 {
		return "", false, true // el usuario canceló
	}
	defer procFree.Call(pidl)
	buf := make([]uint16, 1024)
	r, _, _ := procPath.Call(pidl, uintptr(unsafe.Pointer(&buf[0])))
	if r == 0 {
		return "", false, false
	}
	return syscall.UTF16ToString(buf), true, false
}

func browsePowerShell(start string) (string, error) {
	ps := `[Console]::OutputEncoding=[Text.Encoding]::UTF8;` +
		`Add-Type -AssemblyName System.Windows.Forms;` +
		`$f=New-Object System.Windows.Forms.FolderBrowserDialog;` +
		`$f.Description='Elige tu carpeta de Minecraft (normalmente .minecraft)';` +
		`$f.ShowNewFolderButton=$false;` +
		`if($args[0] -and (Test-Path -LiteralPath $args[0])){$f.SelectedPath=$args[0]};` +
		`$o=New-Object System.Windows.Forms.Form;$o.TopMost=$true;$o.WindowState='Minimized';$o.Show();` +
		`if($f.ShowDialog($o) -eq 'OK'){Write-Output $f.SelectedPath};$o.Close()`
	cmd := exec.Command("powershell", "-NoProfile", "-STA", "-Command", ps, start)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.Output()
	if err != nil {
		return "", errors.New("no he podido abrir el selector de carpetas; escribe la ruta a mano")
	}
	return strings.TrimSpace(string(out)), nil
}

// openURL abre una dirección con el navegador predeterminado usando la API de Windows (sin rundll32).
func openURL(u string) bool {
	verb, _ := syscall.UTF16PtrFromString("open")
	target, err := syscall.UTF16PtrFromString(u)
	if err != nil {
		return false
	}
	proc := syscall.NewLazyDLL("shell32.dll").NewProc("ShellExecuteW")
	r, _, _ := proc.Call(0, uintptr(unsafe.Pointer(verb)), uintptr(unsafe.Pointer(target)), 0, 0, 1)
	return r > 32
}

func freeSpace(path string) (uint64, bool) {
	k := syscall.NewLazyDLL("kernel32.dll")
	proc := k.NewProc("GetDiskFreeSpaceExW")
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return 0, false
	}
	var free, total, totalFree uint64
	r, _, _ := proc.Call(uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&free)), uintptr(unsafe.Pointer(&total)), uintptr(unsafe.Pointer(&totalFree)))
	if r == 0 {
		return 0, false
	}
	return free, true
}

func hideWindow(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true} }

func totalRAMGB() int {
	k := syscall.NewLazyDLL("kernel32.dll")
	proc := k.NewProc("GlobalMemoryStatusEx")
	var ms struct {
		Length               uint32
		MemoryLoad           uint32
		TotalPhys            uint64
		AvailPhys            uint64
		TotalPageFile        uint64
		AvailPageFile        uint64
		TotalVirtual         uint64
		AvailVirtual         uint64
		AvailExtendedVirtual uint64
	}
	ms.Length = uint32(unsafe.Sizeof(ms))
	r, _, _ := proc.Call(uintptr(unsafe.Pointer(&ms)))
	if r == 0 {
		return 0
	}
	return int((ms.TotalPhys + 1<<29) >> 30)
}
