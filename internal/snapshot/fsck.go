package snapshot

import (
	"bytes"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

var fsckError = regexp.MustCompile(`(?m)^error in \w+ ([0-9a-f]{40}): (\w+):`)

// fsck has git check the snapshot as the gateway will with index-pack --fsck-objects: an error fails it and a
// warning does not. The preview refuses here, by name, what the gateway would answer as broken_object.
func (g *git) fsck(ctx context.Context, commit string, files []entry) error {
	var out bytes.Buffer
	cmd := g.command(ctx, "fsck", "--no-progress", "--no-dangling", commit)
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	if err == nil {
		return nil
	}
	var named []string
	for _, m := range fsckError.FindAllStringSubmatch(out.String(), -1) {
		// Only the name of the check is taken from what git wrote: the rest quotes the files.
		oid, check, found := m[1], m[2], false
		for _, f := range files {
			if f.oid == oid {
				named, found = append(named, quote(f.path)+" ("+check+")"), true
			}
		}
		if !found {
			named = append(named, "a directory ("+check+")")
		}
	}
	if len(named) == 0 {
		return fmt.Errorf("git fsck of the snapshot failed: %w", err)
	}
	slices.Sort(named)
	named = slices.Compact(named)
	more := ""
	if len(named) > listed {
		more = fmt.Sprintf(" and %d more", len(named)-listed)
	}
	return refuse("git's fsck fails, as the gateway's check would, for %s%s; fix each file, or leave it out with --exclude PATH",
		strings.Join(named[:min(len(named), listed)], ", "), more)
}
