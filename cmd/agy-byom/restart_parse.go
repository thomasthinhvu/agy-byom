package main

import (
	"encoding/json"
	"strconv"
	"strings"
)

// parseDarwinPS reads `ps -axo pid=,ppid=,command=` and keeps processes
// running from inside an Antigravity .app bundle. uid is unused: ps already
// lists every user's processes, and only the caller's can be signalled anyway,
// so quitting goes through the user's own Apple Events.
func parseDarwinPS(out string, _ int) []rawProc {
	var procs []rawProc
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		pid, err1 := strconv.Atoi(f[0])
		ppid, err2 := strconv.Atoi(f[1])
		if err1 != nil || err2 != nil {
			continue
		}
		cmd := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(strings.TrimPrefix(line, f[0])), f[1]))
		const marker = ".app/Contents/MacOS/"
		i := strings.Index(cmd, marker)
		if i < 0 || !strings.Contains(strings.ToLower(cmd[:i]), "antigravity") {
			continue
		}
		rest := cmd[i+len(marker):]
		exeEnd := i + len(marker)
		if sp := strings.IndexByte(rest, ' '); sp >= 0 {
			exeEnd += sp
		} else {
			exeEnd = len(cmd)
		}
		procs = append(procs, rawProc{PID: pid, PPID: ppid, Exe: cmd[:exeEnd], Args: strings.Fields(cmd[exeEnd:])})
	}
	return procs
}

// darwinBundle returns the .app directory containing exe.
func darwinBundle(exe string) string {
	if i := strings.Index(exe, ".app/"); i >= 0 {
		return exe[:i+len(".app")]
	}
	return exe
}

// parseWindowsProcs reads the JSON of Get-CimInstance | ConvertTo-Json, which
// is an object for one process, an array for several and empty for none.
func parseWindowsProcs(b []byte) ([]rawProc, error) {
	b = []byte(strings.TrimSpace(string(b)))
	if len(b) == 0 {
		return nil, nil
	}
	type row struct {
		ProcessId       int    `json:"ProcessId"`
		ParentProcessId int    `json:"ParentProcessId"`
		ExecutablePath  string `json:"ExecutablePath"`
		CommandLine     string `json:"CommandLine"`
	}
	var rows []row
	if b[0] == '[' {
		if err := json.Unmarshal(b, &rows); err != nil {
			return nil, err
		}
	} else {
		var one row
		if err := json.Unmarshal(b, &one); err != nil {
			return nil, err
		}
		rows = []row{one}
	}
	var procs []rawProc
	for _, r := range rows {
		procs = append(procs, rawProc{PID: r.ProcessId, PPID: r.ParentProcessId, Exe: r.ExecutablePath, Args: strings.Fields(r.CommandLine)})
	}
	return procs, nil
}

// statParentPID extracts the parent pid (4th field) of /proc/<pid>/stat.
func statParentPID(stat string) int {
	i := strings.LastIndexByte(stat, ')')
	if i < 0 {
		return 0
	}
	f := strings.Fields(stat[i+1:])
	if len(f) < 2 {
		return 0
	}
	n, _ := strconv.Atoi(f[1])
	return n
}

// statState returns the one-letter state (3rd field) of /proc/<pid>/stat.
func statState(stat string) string {
	i := strings.LastIndexByte(stat, ')')
	if i < 0 {
		return ""
	}
	f := strings.Fields(stat[i+1:])
	if len(f) == 0 {
		return ""
	}
	return f[0]
}
