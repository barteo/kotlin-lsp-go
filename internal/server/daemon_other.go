//go:build !linux && !darwin

package server

import (
	"errors"
	"os/exec"
)

var errNoDaemon = errors.New("there is none on this system")

func runtimeDir() (string, error) { return "", errNoDaemon }

func lockFile(string) (func(), error) { return nil, errNoDaemon }

func detach(*exec.Cmd) {}
