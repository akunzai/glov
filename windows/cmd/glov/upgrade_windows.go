package main

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/akunzai/glov/windows/internal/broker"
	"github.com/akunzai/glov/windows/internal/service"
	"github.com/akunzai/glov/windows/internal/upgrade"
	"github.com/akunzai/glov/windows/internal/winsec"
)

// runUpgrade is glov host upgrade. With --json a failure is printed as
// {"status":"error"} on stdout, and glov exits 1 without a message.
func runUpgrade(o upgradeOptions, cache string) error {
	err := upgradeGlov(o, cache)
	if err != nil && o.json {
		if _, ok := errors.AsType[exitCode](err); !ok {
			printJSON(map[string]string{"status": "error", "error": err.Error()})
			return exitCode(exitFailure)
		}
	}
	return err
}

func upgradeGlov(o upgradeOptions, cache string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	if p, err := filepath.EvalSymlinks(self); err == nil {
		self = p
	}
	source := upgrade.IsSourceBuild(self, version)
	if !o.check {
		if source {
			return fmt.Errorf("glov is a development build (%s, %s): build and install it with mise run windows:install instead of upgrading in place", version, self)
		}
		if !o.noInstall && !o.dryRun && winsec.Elevated() {
			return errors.New("run glov host upgrade from a non-elevated shell: it runs glov host install, which refuses an elevated one")
		}
	}
	if cache != "" {
		if cache, err = filepath.Abs(cache); err != nil {
			return err
		}
	}

	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	client := upgrade.NewClient("glov/"+version, os.Getenv)
	fetchCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	rel, err := client.FetchRelease(fetchCtx, o.version)
	cancel()
	if err != nil {
		return err
	}
	chk := upgrade.NewCheck(version, rel, o.version != "")
	if !source {
		chk.InstallDir = service.BinDir()
	}
	if o.version == "" {
		upgrade.SaveState(upgrade.StatePath(service.Home()), upgrade.State{LastCheck: time.Now().Unix(), LatestSeen: chk.LatestVersion})
	}

	if o.check {
		chk.Status = "up_to_date"
		if chk.UpdateAvailable {
			chk.Status = "update_available"
		}
		if o.json {
			return printJSON(chk)
		}
		printCheck(chk, source, o.version != "")
		return nil
	}
	if !chk.UpdateAvailable && !o.force {
		chk.Status = "up_to_date"
		if o.json {
			return printJSON(chk)
		}
		fmt.Printf("glov %s is already up to date (latest: %s)\n", version, chk.LatestTag)
		return nil
	}
	if chk.AssetURL == "" || chk.ChecksumURL == "" {
		return fmt.Errorf("release %s has no %s archive and .sha256 checksum", chk.LatestTag, upgrade.ArchiveName(chk.LatestVersion))
	}
	if o.dryRun {
		chk.Status = "dry_run"
		if o.json {
			return printJSON(chk)
		}
		fmt.Printf("dry run: would upgrade glov %s to %s\n", version, chk.LatestTag)
		fmt.Printf("  archive: %s\n", chk.AssetURL)
		fmt.Printf("  install: %s\n", chk.InstallDir)
		if !o.noInstall {
			fmt.Println("  then:    glov host install" + cacheArg(cache) + " from the unpacked archive (restarts glovd)")
		}
		return nil
	}
	// glovd cannot list running exec jobs, so unlike macOS there is no
	// impact to check: without --yes, only a yes on a console proceeds.
	if !o.yes && !o.noInstall {
		if o.json || !isConsole(os.Stdin) {
			return errors.New("glov host upgrade restarts glovd, which cuts off running exec jobs and share syncs (VMs keep running); not upgrading without confirmation: rerun with --yes, or on a console")
		}
		q := fmt.Sprintf("Upgrade glov %s to %s? glovd restarts, which cuts off running exec jobs and share syncs; VMs keep running. [y/N] ", upgrade.Normalize(version), chk.LatestTag)
		if !confirm(q) {
			fmt.Fprintln(os.Stderr, "nothing changed")
			return nil
		}
	}

	work, err := os.MkdirTemp("", "glov-upgrade-")
	if err != nil {
		return err
	}
	keep := false
	defer func() {
		if !keep {
			os.RemoveAll(work)
		}
	}()
	progress := func(line string) {
		if !o.json {
			fmt.Fprintln(os.Stderr, line)
		}
	}
	progress(fmt.Sprintf("downloading %s (%s)", chk.AssetName, chk.LatestTag))
	archive, err := client.Download(ctx, chk, work, progress)
	if err != nil {
		return err
	}
	stage, err := upgrade.Extract(archive, filepath.Join(work, "release"))
	if err != nil {
		return err
	}
	os.Remove(archive)
	newBroker := filepath.Join(stage, service.BrokerBinary)
	bs := checkBrokerUpdate(ctx, newBroker)
	chk.BrokerUpdate, chk.BrokerUpdateReason = bs.Update, bs.Reason

	if o.noInstall {
		keep = true
		chk.Status = "downloaded"
		chk.InstallDir = stage
		if o.json {
			return printJSON(chk)
		}
		fmt.Printf("unpacked glov %s in %s; install it with:\n  & '%s' host install%s\n", chk.LatestTag, stage, filepath.Join(stage, "glov.exe"), cacheArg(cache))
		if note := upgrade.FormatBrokerNotice(chk, filepath.Join(stage, "glov.exe"), true); note != "" {
			fmt.Print(note)
		}
		return nil
	}

	installArgs := []string{"host", "install"}
	if cache != "" {
		installArgs = append(installArgs, "--cache", cache)
	}
	cmd := exec.Command(filepath.Join(stage, "glov.exe"), installArgs...)
	cmd.Dir = stage
	var captured bytes.Buffer
	if o.json {
		cmd.Stdout, cmd.Stderr = &captured, &captured
	} else {
		// With a console, glov host install asks Windows for the administrator
		// approval glov-broker needs.
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	}
	if err := cmd.Run(); err != nil {
		keep = true
		detail := strings.TrimSpace(captured.String())
		if detail != "" {
			detail = ": " + detail
		}
		return fmt.Errorf("glov host install from %s failed (%v)%s; the unpacked release stays there to retry", stage, err, detail)
	}

	chk.Status = "upgraded"
	// glov host install may have brought glov-broker up to date.
	bs = checkBrokerUpdate(ctx, newBroker)
	chk.BrokerUpdate, chk.BrokerUpdateReason = bs.Update, bs.Reason
	// glov host install puts glov-broker.exe beside glov.exe in BinDir;
	// an older release, without that, has it only in the unpacked folder.
	brokerFrom := filepath.Join(service.BinDir(), "glov.exe")
	if chk.BrokerUpdate != upgrade.BrokerUpdateNone && !sameContent(newBroker, filepath.Join(service.BinDir(), service.BrokerBinary)) {
		keep = true
		brokerFrom = filepath.Join(stage, "glov.exe")
	}
	if o.json {
		return printJSON(chk)
	}
	fmt.Printf("upgraded glov to %s in %s\n", chk.LatestTag, service.BinDir())
	if note := upgrade.FormatBrokerNotice(chk, brokerFrom, false); note != "" {
		fmt.Print(note)
	}
	return nil
}

// checkBrokerUpdate compares the running glov-broker (via non-elevated
// MethodHello) against the unpacked release's glov-broker (--info).
func checkBrokerUpdate(ctx context.Context, newBrokerExe string) upgrade.BrokerStatus {
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	h, probeErr := broker.Probe(probeCtx)
	cancel()

	var running *upgrade.BrokerInfo
	switch {
	case probeErr == nil:
		running = &upgrade.BrokerInfo{Protocol: h.Protocol, Revision: h.Revision, Version: h.Version}
	case errors.Is(probeErr, broker.ErrNotInstalled):
		running = nil
	default:
		return upgrade.BrokerStatus{Update: upgrade.BrokerUpdateRequired, Reason: probeErr.Error()}
	}

	infoCtx, infoCancel := context.WithTimeout(ctx, 5*time.Second)
	defer infoCancel()
	out, err := exec.CommandContext(infoCtx, newBrokerExe, "--info").Output()
	if err != nil {
		// Older releases predate --info and speak protocol 1 with baseline revision 1.
		return upgrade.CompareBroker(running, upgrade.BrokerInfo{Protocol: 1, MinProtocol: 1, Revision: 1})
	}
	var target upgrade.BrokerInfo
	if err := json.Unmarshal(out, &target); err != nil {
		return upgrade.CompareBroker(running, upgrade.BrokerInfo{Protocol: 1, MinProtocol: 1, Revision: 1})
	}
	return upgrade.CompareBroker(running, target)
}

func cacheArg(cache string) string {
	if cache == "" {
		return ""
	}
	return " --cache '" + cache + "'"
}

// sameContent reports whether files a and b both exist with one SHA-256.
func sameContent(a, b string) bool {
	ha, err := upgrade.FileSHA256(a)
	if err != nil {
		return false
	}
	hb, err := upgrade.FileSHA256(b)
	return err == nil && ha == hb
}

func printCheck(c upgrade.Check, source, pinned bool) {
	fmt.Println("current version:", c.CurrentVersion)
	if pinned {
		fmt.Println("target release: ", c.LatestTag)
	} else {
		fmt.Println("latest release: ", c.LatestTag)
	}
	switch {
	case !c.UpdateAvailable:
		fmt.Println("glov is up to date")
	case source:
		fmt.Printf("update available: %s -> %s; this is a development build: mise run windows:install builds and installs it\n", c.CurrentVersion, c.LatestTag)
	default:
		fmt.Printf("update available: %s -> %s; run glov host upgrade to install it\n", c.CurrentVersion, c.LatestTag)
	}
}

func printJSON(v any) error {
	out, err := json.Marshal(v, jsontext.WithIndent("  "), json.Deterministic(true))
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(os.Stdout, "%s\n", out)
	return err
}

// startNotice asks for the update notice in the background, when args may
// print it; the channel gets the line, or "", within NoticeTimeout. An
// agent's session takes the console over for hours, so its notice is printed
// here, from the last check, and this check is left to the next run.
func startNotice(name string, args []string) <-chan string {
	if name == "agent" {
		args = append([]string{name}, args[1:]...) // glov claude is glov agent claude
	}
	self, _ := os.Executable()
	if !upgrade.ShouldNotice(args, os.Getenv, isConsole(os.Stderr), version, self) {
		return nil
	}
	state := upgrade.StatePath(service.Home())
	if name == "agent" {
		if line := upgrade.CachedNotice(version, state); line != "" {
			fmt.Fprintln(os.Stderr, line)
		}
	}
	ch := make(chan string, 1)
	go func() {
		client := upgrade.NewClient("glov/"+version, os.Getenv)
		ch <- upgrade.CheckNotice(context.Background(), client, version, state, time.Now())
	}()
	if name == "agent" {
		return nil
	}
	return ch
}

// printNotice prints the notice once ready, waiting at most a little past
// its request's own timeout.
func printNotice(ch <-chan string, w io.Writer) {
	if ch == nil {
		return
	}
	select {
	case line := <-ch:
		if line != "" {
			fmt.Fprintln(w, line)
		}
	case <-time.After(upgrade.NoticeTimeout + 500*time.Millisecond):
	}
}
