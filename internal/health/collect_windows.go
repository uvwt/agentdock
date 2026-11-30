//go:build windows

package health

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	kernel32DLL                = windows.NewLazySystemDLL("kernel32.dll")
	procGetSystemTimes         = kernel32DLL.NewProc("GetSystemTimes")
	procGlobalMemoryStatusEx   = kernel32DLL.NewProc("GlobalMemoryStatusEx")
	procGetTickCount64         = kernel32DLL.NewProc("GetTickCount64")
)

type memoryStatusEx struct {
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

func collectSystemSnapshot(ctx context.Context) (Snapshot, error) {
	idle1, kernel1, user1, err := readWindowsSystemTimes()
	if err != nil {
		return Snapshot{}, err
	}

	if err := sleepWithContext(ctx, DefaultCPUWindow); err != nil {
		return Snapshot{}, err
	}

	idle2, kernel2, user2, err := readWindowsSystemTimes()
	if err != nil {
		return Snapshot{}, err
	}

	memStats, err := collectWindowsMemory()
	if err != nil {
		return Snapshot{}, err
	}

	diskStats, err := collectWindowsDisk()
	if err != nil {
		return Snapshot{}, err
	}

	uptimeSecs := collectWindowsUptime()

	return Snapshot{
		OS:            runtime.GOOS,
		CPUPercent:    computeWindowsCPUPercent(idle1, kernel1, user1, idle2, kernel2, user2),
		Memory:        memStats,
		Disk:          diskStats,
		Load:          nil,
		UptimeSeconds: uptimeSecs,
		CollectedAt:   time.Now().UTC().Truncate(time.Second),
	}, nil
}

func readWindowsSystemTimes() (idle, kernel, user uint64, err error) {
	var idleFT, kernelFT, userFT windows.Filetime
	r1, _, callErr := procGetSystemTimes.Call(
		uintptr(unsafe.Pointer(&idleFT)),
		uintptr(unsafe.Pointer(&kernelFT)),
		uintptr(unsafe.Pointer(&userFT)),
	)
	if r1 == 0 {
		return 0, 0, 0, fmt.Errorf("GetSystemTimes failed: %w", callErr)
	}
	return filetimeToUint64(idleFT), filetimeToUint64(kernelFT), filetimeToUint64(userFT), nil
}

func filetimeToUint64(ft windows.Filetime) uint64 {
	return uint64(ft.HighDateTime)<<32 | uint64(ft.LowDateTime)
}

func collectWindowsMemory() (MemoryStats, error) {
	var status memoryStatusEx
	status.Length = uint32(unsafe.Sizeof(status))
	r1, _, callErr := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&status)))
	if r1 == 0 {
		return MemoryStats{}, fmt.Errorf("GlobalMemoryStatusEx failed: %w", callErr)
	}
	var used uint64
	if status.TotalPhys > status.AvailPhys {
		used = status.TotalPhys - status.AvailPhys
	}
	return MemoryStats{
		UsedBytes:   used,
		TotalBytes:  status.TotalPhys,
		UsedPercent: calcPercent(used, status.TotalPhys),
	}, nil
}

func collectWindowsDisk() (DiskStats, error) {
	drive := normalizeWindowsSystemDrive(os.Getenv("SystemDrive"))
	pathPtr, err := windows.UTF16PtrFromString(drive)
	if err != nil {
		return DiskStats{}, fmt.Errorf("encode system drive %q: %w", drive, err)
	}
	var freeAvail, totalBytes, totalFree uint64
	if err := windows.GetDiskFreeSpaceEx(pathPtr, &freeAvail, &totalBytes, &totalFree); err != nil {
		return DiskStats{}, fmt.Errorf("GetDiskFreeSpaceEx(%s): %w", drive, err)
	}
	var used uint64
	if totalBytes > totalFree {
		used = totalBytes - totalFree
	}
	return DiskStats{
		Path:        drive,
		UsedBytes:   used,
		TotalBytes:  totalBytes,
		UsedPercent: calcPercent(used, totalBytes),
	}, nil
}

func collectWindowsUptime() uint64 {
	r1, _, _ := procGetTickCount64.Call()
	return uint64(r1) / 1000
}
