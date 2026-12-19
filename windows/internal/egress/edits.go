package egress

import (
	"fmt"
	"slices"
	"strings"
)

// EditKind says which egress edit an Edit is.
type EditKind int

const (
	// EditAllowlist is glov egress allow or remove, from an MCP client or
	// the CLI. Applying only passes its gate: the allowlist changes
	// through Allowing and Removing.
	EditAllowlist EditKind = iota
	// EditMode is glov vm configure --egress open or restricted.
	EditMode
	// EditGrant is glov secret grant.
	EditGrant
	// EditRevoke is glov secret revoke.
	EditRevoke
)

// Edit is an edit of a VM's egress that carries a security rule.
type Edit struct {
	Kind EditKind
	// Allow, MCP and Private describe an EditAllowlist: allowing (not
	// removing) hosts, from an MCP client, as private-network hosts.
	Allow, MCP, Private bool
	// Open is the mode an EditMode asks for.
	Open bool
	// AllowPlainSecrets is the owner's say (--allow-plain-secrets) for an
	// EditMode or EditGrant.
	AllowPlainSecrets bool
	// Names are the secrets of an EditGrant or EditRevoke.
	Names []string
}

// EditRefusalCode is why an edit was refused.
type EditRefusalCode string

const (
	// EditRefusedFailed is a plain failure; only another edit succeeds.
	EditRefusedFailed EditRefusalCode = "failed"
	// EditRefusedPlainSecrets needs the owner's say: Retry is the command.
	EditRefusedPlainSecrets EditRefusalCode = "plainSecrets"
)

// EditRefusal is the error of an edit that is not allowed. Its Error is what
// the caller is told; Retry is the command that goes through once the owner
// agrees, empty when none does.
type EditRefusal struct {
	Code  EditRefusalCode
	Retry string
	Msg   string
}

func (r *EditRefusal) Error() string { return r.Msg }

func plainSecretsRefusal(vm string, plain []string, retry string) *EditRefusal {
	return &EditRefusal{EditRefusedPlainSecrets, retry, fmt.Sprintf("VM %s would hold %s as real values in tmpfs while open, and then any host could receive them; if that is acceptable, run %s", vm, strings.Join(plain, ", "), retry)}
}

// Applying is s of VM vm with edit applied, or a *EditRefusal. tmpfs are the
// secrets the VM's harnesses take as real values in tmpfs.
//
//   - An MCP client may change the allowlist only where MCPEdits is on,
//     and never allows a private-network host.
//   - Opening the VM, or granting a secret to an open one, that would hold
//     a tmpfs secret as a real value needs AllowPlainSecrets; those
//     secrets become PlainSecrets. Restricting clears PlainSecrets; a
//     revoke leaves it.
//
// It mirrors the macOS daemon's VMConfig.Egress.applying;
// testdata/egress/edits.json keeps the two in step.
func (s Settings) Applying(edit Edit, vm string, tmpfs []string) (Settings, error) {
	s.Secrets, s.PlainSecrets = slices.Clone(s.Secrets), slices.Clone(s.PlainSecrets)
	inTmpfs := func(n string) bool { return slices.Contains(tmpfs, n) }
	switch edit.Kind {
	case EditAllowlist:
		if edit.MCP && !s.MCPEdits {
			verb := "remove"
			if edit.Allow {
				verb = "allow"
			}
			return s, &EditRefusal{EditRefusedFailed, "", fmt.Sprintf("VM %s does not let MCP clients change its egress allowlist: ask the user to run glov egress %s %s ..., or to opt in with glov egress mcp %s on", vm, verb, vm, vm)}
		}
		if edit.Private && edit.MCP {
			return s, &EditRefusal{EditRefusedFailed, "", fmt.Sprintf("MCP clients cannot allow private-network hosts: ask the user to run glov egress allow %s <host> --private", vm)}
		}
	case EditMode:
		if !edit.Open {
			s.Open, s.PlainSecrets = false, nil
			break
		}
		plain := slices.DeleteFunc(slices.Clone(s.Secrets), func(n string) bool { return !inTmpfs(n) })
		if len(plain) > 0 && !edit.AllowPlainSecrets {
			return s, plainSecretsRefusal(vm, plain, "glov vm configure "+vm+" --egress open --allow-plain-secrets")
		}
		if len(plain) == 0 {
			plain = nil
		}
		s.Open, s.PlainSecrets = true, plain
	case EditGrant:
		if s.Open {
			plain := slices.DeleteFunc(slices.Clone(edit.Names), func(n string) bool { return !inTmpfs(n) })
			if len(plain) > 0 && !edit.AllowPlainSecrets {
				return s, plainSecretsRefusal(vm, plain, "glov secret grant "+vm+" "+strings.Join(edit.Names, " ")+" --allow-plain-secrets")
			}
			for _, n := range plain {
				if !slices.Contains(s.PlainSecrets, n) {
					s.PlainSecrets = append(s.PlainSecrets, n)
				}
			}
		}
		for _, n := range edit.Names {
			if !slices.Contains(s.Secrets, n) {
				s.Secrets = append(s.Secrets, n)
			}
		}
	case EditRevoke:
		if missing := slices.DeleteFunc(slices.Clone(edit.Names), func(n string) bool { return slices.Contains(s.Secrets, n) }); len(missing) > 0 {
			return s, &EditRefusal{EditRefusedFailed, "", fmt.Sprintf("VM %s was not granted %s", vm, strings.Join(missing, ", "))}
		}
		s.Secrets = slices.DeleteFunc(s.Secrets, func(n string) bool { return slices.Contains(edit.Names, n) })
		if len(s.Secrets) == 0 {
			s.Secrets = nil
		}
	}
	return s, nil
}

// TmpfsSecrets splits the granted secrets of tmpfs, in grant order, into
// those the guest may hold as real values and those withheld: while open,
// only the ones in PlainSecrets reach it, since any host could otherwise
// receive the rest.
func (s Settings) TmpfsSecrets(tmpfs []string) (deliver, withheld []string) {
	for _, n := range s.Secrets {
		switch {
		case !slices.Contains(tmpfs, n):
		case s.Open && !slices.Contains(s.PlainSecrets, n):
			withheld = append(withheld, n)
		default:
			deliver = append(deliver, n)
		}
	}
	return deliver, withheld
}
