//go:build windows

package antigravity

import (
	"os/exec"
	"syscall"
	"unsafe"
)

const winCreateNoWindow = 0x08000000

// runHiddenCmd runs a console program without flashing a window: the gateway
// runs hidden (Startup launcher), so a plain child would open a console.
func runHiddenCmd(name string, args ...string) ([]byte, error) {
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: winCreateNoWindow}
	return cmd.CombinedOutput()
}

func readWinEnvRegistry(machine bool, names []string) (map[string]string, error) {
	root, path := syscall.Handle(syscall.HKEY_CURRENT_USER), `Environment`
	if machine {
		root, path = syscall.HKEY_LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\Session Manager\Environment`
	}
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	var k syscall.Handle
	if err := syscall.RegOpenKeyEx(root, p, 0, syscall.KEY_READ, &k); err != nil {
		return nil, err
	}
	defer syscall.RegCloseKey(k)
	out := make(map[string]string, len(names))
	for _, n := range names {
		np, err := syscall.UTF16PtrFromString(n)
		if err != nil {
			continue
		}
		var typ, size uint32
		if syscall.RegQueryValueEx(k, np, nil, &typ, nil, &size) != nil || size < 2 {
			continue // not set
		}
		buf := make([]uint16, size/2+1)
		if syscall.RegQueryValueEx(k, np, nil, &typ, (*byte)(unsafe.Pointer(&buf[0])), &size) != nil {
			continue
		}
		out[n] = syscall.UTF16ToString(buf)
	}
	return out, nil
}
