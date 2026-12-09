package doctor

import (
	"errors"
	"fmt"
	"strings"
)

// checkPipeSDDL verifies an SDDL security descriptor's DACL: it must be
// protected (no inherited entries) and every allow entry must name the
// user, which isUser decides for an entry's trustee: a SID string or, for a
// well-known account, its SDDL alias (the built-in Administrator account is
// "LA"). Deny entries are fine. Platform independent, so it is tested
// everywhere.
func checkPipeSDDL(sddl string, isUser func(trustee string) bool) error {
	i := strings.Index(sddl, "D:")
	if i < 0 {
		return errors.New("no DACL (everyone has access)")
	}
	dacl := sddl[i+2:]
	k := strings.Index(dacl, "(")
	if k < 0 {
		return errors.New("empty DACL (no access for anyone, including the daemon's user)")
	}
	flags := dacl[:k]
	if strings.ContainsAny(flags, "():") {
		return fmt.Errorf("malformed DACL flags %q", flags)
	}
	if !strings.Contains(flags, "P") {
		return errors.New("the DACL is not protected (inherits entries from the pipe's parent)")
	}
	// The DACL is a run of "(...)" entries; whatever follows must be the
	// SACL ("S:"), whose own entries (a mandatory label, say) are not
	// access grants.
	rest := dacl[k:]
	allows := 0
	for strings.HasPrefix(rest, "(") {
		end := strings.Index(rest, ")")
		if end < 0 {
			return fmt.Errorf("unterminated entry %q", rest)
		}
		ace := rest[1:end]
		rest = rest[end+1:]
		f := strings.Split(ace, ";")
		if len(f) < 6 {
			return fmt.Errorf("malformed entry %q", ace)
		}
		typ, who := f[0], f[len(f)-1]
		switch typ {
		case "D", "OD", "XD":
			continue
		case "A", "OA", "XA":
			allows++
			if !isUser(who) {
				return fmt.Errorf("the DACL also allows %s", who)
			}
		default:
			return fmt.Errorf("unexpected entry type %q", typ)
		}
	}
	if rest != "" && !strings.HasPrefix(rest, "S:") {
		return fmt.Errorf("unexpected text after the DACL: %q", rest)
	}
	if allows == 0 {
		return errors.New("the DACL allows nobody")
	}
	return nil
}
