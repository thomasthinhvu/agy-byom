//go:build windows

package main

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
)

func platformRestartHost(base, _ string) restartHost {
	return restartHost{
		Find: func() ([]appInstance, error) {
			// The Desktop App and the VS Code-based Antigravity IDE; the IDE's
			// hub (agy.exe --hub) inherits the environment of the IDE process.
			ps := `Get-CimInstance Win32_Process -Filter "Name='Antigravity.exe' OR Name='Antigravity IDE.exe'" | Select-Object ProcessId,ParentProcessId,ExecutablePath,CommandLine | ConvertTo-Json -Compress`
			out, err := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", ps).Output()
			if err != nil {
				return nil, err
			}
			procs, err := parseWindowsProcs(out)
			if err != nil {
				return nil, err
			}
			return rootInstances(procs), nil
		},
		Quit: func(i appInstance) error {
			// No /F: a normal close, so Antigravity can handle save prompts.
			return exec.Command("taskkill", "/PID", strconv.Itoa(i.PID), "/T").Run()
		},
		Launch: func(i appInstance, env []string) (func() bool, error) {
			// `start` returns at once, so whether the App stayed up is not known here.
			cmd := exec.Command("cmd", "/c", "start", "", i.Exe)
			cmd.Env = append(os.Environ(), env...)
			if err := cmd.Run(); err != nil {
				return nil, fmt.Errorf("%w", err)
			}
			return nil, nil
		},
	}
}
