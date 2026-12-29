//go:build !linux && !windows

package reclaim

func preserveLabel(source, output string) error { return nil }
