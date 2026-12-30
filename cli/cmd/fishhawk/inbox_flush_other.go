//go:build !linux && !darwin

package main

import "errors"

func flushInboxInput(int) error {
	return errors.New("terminal input flush unsupported")
}
