package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/project"
)

// projectRepo is a running project VM's repository on Windows, with git
// set up to reach the guest.
func projectRepo(ctx context.Context, c caller, vm string) (*project.Repo, error) {
	var info api.VMInfo
	if err := call(ctx, c, api.MethodVMStatus, api.VMParams{VM: vm}, &info); err != nil {
		return nil, err
	}
	if info.Project == nil || info.Project.Sync != api.SyncGit {
		return nil, fmt.Errorf("VM %s is not a project's VM reached through git (glov claude)", info.Name)
	}
	if info.State != "running" {
		return nil, fmt.Errorf("VM %s is %s: glov vm start %s", info.Name, info.State, info.Name)
	}
	repo := newRepo(info.Project.Path, info.Name)
	files, err := sshFilesFor(info.Name)
	if err != nil {
		return nil, err
	}
	if _, err := writeSSHConfig(info.Name, files); err != nil {
		return nil, err
	}
	return repo, useSSH(repo)
}

// projectRemoteCheck is what glov vm delete asks before deleting a
// project's VM: whether to drop the guest commits no local branch has.
// It returns the repository to forget the VM in, if there is one.
func projectRemoteCheck(ctx context.Context, c caller, vm string, yes, force bool) (*project.Repo, error) {
	var info api.VMInfo
	if err := call(ctx, c, api.MethodVMStatus, api.VMParams{VM: vm}, &info); err != nil || info.Name != vm || info.Project == nil || info.Project.Sync != api.SyncGit {
		return nil, nil
	}
	if info.State == "running" {
		if !force {
			return nil, fmt.Errorf("VM %s is running: glov vm stop %s first, which fetches its branches (or pass --force)", info.Name, info.Name)
		}
		fmt.Fprintf(os.Stderr, "warning: %s is running, so commits since its last fetch are not listed (glov vm stop %s fetches them first)\n", info.Name, info.Name)
	} else if err := fetchStopped(ctx, c, info, yes); err != nil {
		return nil, err
	}
	repo := newRepo(info.Project.Path, info.Name)
	lines, err := repo.Unlanded()
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: cannot tell which guest commits are on no local branch of %s, gone with the VM: %v\n", repo.Dir, err)
		if !yes && !confirm("delete the VM anyway? [y/N] ") {
			return nil, errors.New("not deleted")
		}
		return repo, nil
	}
	if len(lines) > 0 {
		fmt.Fprintf(os.Stderr, "%s has guest commits that are on no local branch, gone with the VM:\n%s\n", repo.Dir, "  "+strings.Join(lines, "\n  "))
		if !yes && !confirm("delete them with the VM? [y/N] ") {
			return nil, errors.New("not deleted; glov vm land or git merge brings them in")
		}
	}
	return repo, nil
}

// fetchStopped offers, before glov vm delete, to start stopped project VM
// info and fetch its branches: a VM that Windows or the guest shut down was
// not fetched by glov vm stop, so commits since the last fetch would go
// unlisted. With --yes or without a terminal it only warns. A start or
// fetch that fails stops the delete.
func fetchStopped(ctx context.Context, c caller, info api.VMInfo, yes bool) error {
	unknown := fmt.Sprintf("the guest's commits since %s's last fetch are not listed", info.Name)
	if yes || !isConsole(os.Stdin) {
		fmt.Fprintf(os.Stderr, "warning: %s (glov vm start %s, then glov vm fetch %s, lists them)\n", unknown, info.Name, info.Name)
		return nil
	}
	fmt.Fprintf(os.Stderr, "%s is stopped, so %s\n", info.Name, unknown)
	answer, ok := askLine("start it to fetch them first? [Y/n] ")
	if !ok {
		return errors.New("not deleted: no answer")
	}
	if a := strings.ToLower(strings.TrimSpace(answer)); a != "" && a != "y" && a != "yes" {
		return nil
	}
	fmt.Fprintf(os.Stderr, "starting %s\n", info.Name)
	if err := call(ctx, c, api.MethodVMStart, api.VMParams{VM: info.Name}, &info); err != nil {
		return err
	}
	err := call(ctx, c, api.MethodVMWait, api.WaitParams{VM: info.Name, State: api.WaitGuestReady, Timeout: agentReady.Seconds()}, &info)
	if err == nil {
		err = projectFetch(ctx, c, info)
	}
	fmt.Fprintf(os.Stderr, "stopping %s\n", info.Name)
	// Ctrl+C during the wait must not leave it running.
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	if stopErr := call(stopCtx, c, api.MethodVMStop, api.StopParams{VM: info.Name}, &info); err == nil {
		err = stopErr
	}
	if err != nil {
		return fmt.Errorf("not deleted: %w (glov vm delete %s --yes deletes it without the fetch)", err, info.Name)
	}
	fmt.Fprintf(os.Stderr, "fetched %s's branches into %s\n", info.Name, info.Project.Path)
	return nil
}

// runLand is glov vm land (project.Repo's Land) on a running project VM.
// reviewed is --yes's commit, "" to ask.
func runLand(ctx context.Context, c caller, vm, branch, reviewed string) error {
	repo, err := projectRepo(ctx, c, vm)
	if err != nil {
		return err
	}
	return repo.Land(branch, func(question, commit string) error {
		if commit == "" && (reviewed != "" || !isConsole(os.Stdin)) {
			return errors.New("not landed: whether the guest loses commits needs your answer in a terminal, without --yes")
		}
		if reviewed != "" {
			return project.Reviewed(reviewed, commit)
		}
		if !isConsole(os.Stdin) {
			return fmt.Errorf("landing them needs your yes: run in a terminal, or with --yes=%s once you reviewed them", commit)
		}
		if a := strings.ToLower(strings.TrimSpace(ask(question))); a != "y" && a != "yes" {
			return errors.New("not landed")
		}
		return nil
	})
}
