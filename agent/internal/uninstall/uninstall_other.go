//go:build !linux && !windows

package uninstall

func (e *Executor) removeService(_ string, _ bool) bool { return false }
