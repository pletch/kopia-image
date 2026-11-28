package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// What an elevated run that the web UI waits for is doing, for the page to
// say: "prompt" until the administrator prompt was approved, then "running"
// until the program ends.
const (
	stageNone    = ""
	stagePrompt  = "prompt"
	stageRunning = "running"
)

// passwordTimeout bounds "kopia image password".
const passwordTimeout = 30 * time.Second

func (s *shell) setElevationStage(stage string) {
	s.elevationStage.Store(stage)
}

func (s *shell) currentElevationStage() string {
	v, _ := s.elevationStage.Load().(string)

	return v
}

// repositoryPassword returns the saved password of the repository connection
// configFile, as kopia reads it for this account, for a kopia started as
// administrator: another account may approve the prompt, and that one
// cannot read this account's saved password.
func (s *shell) repositoryPassword(configFile string) (string, error) {
	if s.readPassword != nil {
		return s.readPassword(configFile)
	}

	ctx, cancel := context.WithTimeout(context.Background(), passwordTimeout)
	defer cancel()

	var stdout, stderr bytes.Buffer

	cmd := exec.CommandContext(ctx, s.kopiaPath, "--config-file", configFile, "image", "password") //nolint:gosec
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	hideConsoleWindow(cmd)

	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}

		return "", fmt.Errorf("unable to read the repository password: %s", msg)
	}

	if stdout.Len() == 0 {
		return "", errors.New("unable to read the repository password: kopia printed none")
	}

	return stdout.String(), nil
}
