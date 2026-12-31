package project

import (
	"slices"
	"strings"
)

// SetupStep is a step of setting up a project's VM that comes after its
// creation, and may ask the owner. glovd keeps the ones not done yet
// (api.Project.Pending), so that the next run finishes them. The texts are
// macOS glov's.
type SetupStep string

// RemotesStep offers the repositories of the project's git remotes.
const RemotesStep SetupStep = "remotes"

const secretsPrefix = "secrets:"

// SecretsStep grants the stored secrets of harness, a profile's name.
func SecretsStep(harness string) SetupStep { return SetupStep(secretsPrefix + harness) }

// Harness is the harness of a SecretsStep.
func (s SetupStep) Harness() (string, bool) { return strings.CutPrefix(string(s), secretsPrefix) }

// Summary is what a run that finishes s says it does.
func (s SetupStep) Summary() string {
	if h, ok := s.Harness(); ok {
		return h + "'s secrets"
	}
	return "the repositories of the git remotes"
}

// SetupSteps are the steps a new VM starts with. A project outside git has
// no remotes.
func SetupSteps(harness string, isGit bool) []SetupStep {
	steps := []SetupStep{SecretsStep(harness)}
	if isGit {
		steps = append(steps, RemotesStep)
	}
	return steps
}

// Resumable are the steps of pending a run can do now: not the secrets of a
// harness the VM does not have yet, which wait for the run that adds it,
// nor a step of a newer glov.
func Resumable(pending, harnesses []string) []SetupStep {
	var steps []SetupStep
	for _, p := range pending {
		s := SetupStep(p)
		if h, ok := s.Harness(); s == RemotesStep || ok && slices.Contains(harnesses, h) {
			steps = append(steps, s)
		}
	}
	return steps
}
