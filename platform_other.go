//go:build !windows

package main

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

func browseFolder(start string) (string, error) {
	return "", errors.New("selector de carpetas solo en Windows; escribe la ruta a mano")
}

func freeSpace(path string) (uint64, bool) {
	var s syscall.Statfs_t
	if err := syscall.Statfs(path, &s); err != nil {
		return 0, false
	}
	return s.Bavail * uint64(s.Bsize), true
}

func hideWindow(cmd *exec.Cmd) {}

func openURL(u string) bool { return false }

func totalRAMGB() int {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, "MemTotal:") {
			f := strings.Fields(l)
			if len(f) >= 2 {
				kb, _ := strconv.ParseInt(f[1], 10, 64)
				return int((kb*1024 + 1<<29) >> 30)
			}
		}
	}
	return 0
}
