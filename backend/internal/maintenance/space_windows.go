package maintenance

import (
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

func sameVolume(a, b string) bool {
	x, e1 := filepath.Abs(a)
	y, e2 := filepath.Abs(b)
	return e1 != nil || e2 != nil || strings.EqualFold(filepath.VolumeName(x), filepath.VolumeName(y))
}

func diskAvailable(dir string) (uint64, error) {
	path, err := filepath.Abs(dir)
	if err != nil {
		return 0, err
	}
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	var free uint64
	err = windows.GetDiskFreeSpaceEx(ptr, &free, nil, nil)
	return free, err
}
