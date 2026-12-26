package dockercli

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/docker/docker/client"
)

// applyHostMetadata treats ownership and modes as part of the recovered file,
// including a read-back check for filesystems that do not retain those changes.
func applyHostMetadata(ctx context.Context, c *client.Client, id, target, owner, mode string) (string, error) {
	if owner != "" {
		if !ownerRe.MatchString(owner) {
			return "", fmt.Errorf("invalid owner %q", owner)
		}
		if _, err := ExecCapture(ctx, c, id, []string{"chown", owner, target}); err != nil {
			return "", fmt.Errorf("setting ownership on %s: %w", target, err)
		}
	}
	if mode != "" {
		if !modeRe.MatchString(mode) {
			return "", fmt.Errorf("invalid mode %q", mode)
		}
		if _, err := ExecCapture(ctx, c, id, []string{"chmod", mode, target}); err != nil {
			return "", fmt.Errorf("setting mode on %s: %w", target, err)
		}
	}
	out, err := ExecCapture(ctx, c, id, []string{"stat", "-c", "%u:%g|%a", target})
	if err != nil {
		return "", fmt.Errorf("verifying metadata on %s: %w", target, err)
	}
	actualOwner, _, err := checkHostMetadata(string(out), owner, mode)
	if err != nil {
		return "", fmt.Errorf("verifying metadata on %s: %w", target, err)
	}
	return actualOwner, nil
}

func checkHostMetadata(out, owner, mode string) (string, string, error) {
	actualOwner, actualMode, ok := strings.Cut(strings.TrimSpace(out), "|")
	if !ok || !ownerRe.MatchString(actualOwner) || !modeRe.MatchString(actualMode) {
		return "", "", fmt.Errorf("filesystem returned no usable owner and mode")
	}
	if owner != "" && owner != actualOwner {
		return "", "", fmt.Errorf("expected owner %s, found %s", owner, actualOwner)
	}
	if mode != "" {
		want, _ := strconv.ParseUint(mode, 8, 32)
		got, _ := strconv.ParseUint(actualMode, 8, 32)
		if want != got {
			return "", "", fmt.Errorf("expected mode %s, found %s", mode, actualMode)
		}
	}
	return actualOwner, actualMode, nil
}

// hostProjectAccessScript never opens a managed file for writing. It verifies
// access without changing contents, and creates/removes only its own marker in
// the project root to prove the operator can manage files in the directory.
const hostProjectAccessScript = `dir="$1"; shift
[ -d "$dir" ] && [ -r "$dir" ] && [ -w "$dir" ] && [ -x "$dir" ] || { echo "project directory is not readable, writable and searchable"; exit 1; }
marker=$(umask 077; mktemp "$dir/.dockback-access.XXXXXX") || exit 1
trap 'rm -f "$marker"' EXIT INT TERM
for file in "$@"; do
  [ -f "$file" ] && [ -r "$file" ] && [ -w "$file" ] || { echo "project file is not readable and writable: $file"; exit 1; }
done
rm -f "$marker" || exit 1`

func verifyHostProjectAccess(ctx context.Context, c *client.Client, id, dir, owner string, files []string) error {
	if !ownerRe.MatchString(owner) {
		return fmt.Errorf("project owner is unknown; operator access was not verified")
	}
	cmd := append([]string{"sh", "-c", hostProjectAccessScript, "sh", dir}, files...)
	uid, gid, _ := strings.Cut(owner, ":")
	if _, err := CaptureSidecarAsIdentity(ctx, c, id, RuntimeIdentity{UID: uid, GID: gid}, cmd); err != nil {
		return fmt.Errorf("project read/write check as %s: %w", owner, err)
	}
	return nil
}
