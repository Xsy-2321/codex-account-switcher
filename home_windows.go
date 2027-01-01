package main

import (
	"errors"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

type loginScope int

const (
	uncertain loginScope = iota
	shared
	separate
)

// A failed identity lookup must not be interpreted as "different".
// Only open for metadata. Resolve directory junctions, reject file links
// that can redirect a login, and compare file IDs to catch hard links.
type diskID struct{ volume, high, low uint32 }

func identity(path string, directory bool) (diskID, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return diskID{}, err
	}
	flags := uint32(windows.FILE_FLAG_BACKUP_SEMANTICS)
	if !directory {
		flags = windows.FILE_FLAG_OPEN_REPARSE_POINT
	}
	h, err := windows.CreateFile(name, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, flags, 0)
	if err != nil {
		return diskID{}, err
	}
	defer windows.CloseHandle(h)
	var i windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &i); err != nil {
		return diskID{}, err
	}
	if (i.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0) != directory ||
		i.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || (i.FileIndexHigh == 0 && i.FileIndexLow == 0) {
		return diskID{}, errors.New("无法核对本地文件标识")
	}
	return diskID{i.VolumeSerialNumber, i.FileIndexHigh, i.FileIndexLow}, nil
}

func compareHomes(main, other string) loginScope {
	if other == "" {
		return shared
	}
	if !filepath.IsAbs(other) || len(filepath.VolumeName(other)) != 2 ||
		strings.Contains(other[2:], ":") || strings.TrimSpace(other) != other {
		return uncertain
	}
	root, err := windows.UTF16PtrFromString(filepath.VolumeName(other) + "\\")
	if err != nil || windows.GetDriveType(root) != windows.DRIVE_FIXED {
		return uncertain
	}
	a, e1 := identity(main, true)
	b, e2 := identity(other, true)
	if e1 != nil || e2 != nil {
		return uncertain
	}
	if a == b {
		return shared
	}
	a, e1 = identity(filepath.Join(main, "auth.json"), false)
	b, e2 = identity(filepath.Join(other, "auth.json"), false)
	// An API-only home may not have a login file yet.
	if (e1 != nil && e1 != windows.ERROR_FILE_NOT_FOUND) || (e2 != nil && e2 != windows.ERROR_FILE_NOT_FOUND) {
		return uncertain
	}
	if e1 == nil && e2 == nil && a == b {
		return shared
	}
	return separate
}

const homeKey = "CODEX_HOME="

// Only the selected variable is converted to a string. Never log the environment.
func isHomeEntry(line []uint16) bool {
	if len(line) < len(homeKey) {
		return false
	}
	for i, c := range homeKey {
		v := line[i]
		if v >= 'a' && v <= 'z' {
			v -= 'a' - 'A'
		}
		if v != uint16(c) {
			return false
		}
	}
	return true
}

func extractHome(block []uint16) (string, bool) {
	var home string
	found := false
	for len(block) > 0 {
		i := 0
		for i < len(block) && block[i] != 0 {
			i++
		}
		if i == len(block) {
			break
		}
		if i == 0 {
			return home, true
		}
		if isHomeEntry(block[:i]) {
			if found || i == len(homeKey) {
				return "", false
			}
			home = windows.UTF16ToString(block[len(homeKey):i])
			if strings.ContainsRune(home, '\uFFFD') {
				return "", false
			}
			found = true
		}
		block = block[i+1:]
	}
	return "", false
}

// Windows exposes no GetEnvironmentVariable for a different process. Limit
// this read to matching native Codex processes, using x/sys layout offsets.
// Refuse unsupported layouts, partial reads and an environment changing size.
func processHome(pid uint32, started int64) (string, bool) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_INFORMATION|windows.PROCESS_VM_READ, false, pid)
	if err != nil {
		return "", false
	}
	defer windows.CloseHandle(h)
	var wow bool
	if unsafe.Sizeof(uintptr(0)) != 8 || windows.IsWow64Process(h, &wow) != nil || wow || startTime(h) != started {
		return "", false
	}
	var info windows.PROCESS_BASIC_INFORMATION
	if windows.NtQueryInformationProcess(h, windows.ProcessBasicInformation, unsafe.Pointer(&info), uint32(unsafe.Sizeof(info)), nil) != nil || info.PebBaseAddress == nil {
		return "", false
	}
	readWord := func(address uintptr) uintptr {
		var word, n uintptr
		if windows.ReadProcessMemory(h, address, (*byte)(unsafe.Pointer(&word)), unsafe.Sizeof(word), &n) != nil || n != unsafe.Sizeof(word) {
			return 0
		}
		return word
	}
	params := readWord(uintptr(unsafe.Pointer(info.PebBaseAddress)) + unsafe.Offsetof(windows.PEB{}.ProcessParameters))
	if params == 0 {
		return "", false
	}
	envAddr := params + unsafe.Offsetof(windows.RTL_USER_PROCESS_PARAMETERS{}.Environment)
	sizeAddr := params + unsafe.Offsetof(windows.RTL_USER_PROCESS_PARAMETERS{}.EnvironmentSize)
	env, size := readWord(envAddr), readWord(sizeAddr)
	if env == 0 || size < 4 || size > 1<<20 || size%2 != 0 {
		return "", false
	}
	block := make([]uint16, size/2)
	defer clear(block)
	var n uintptr
	if windows.ReadProcessMemory(h, env, (*byte)(unsafe.Pointer(&block[0])), size, &n) != nil ||
		n != size || readWord(envAddr) != env || readWord(sizeAddr) != size {
		return "", false
	}
	return extractHome(block)
}
