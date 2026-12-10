package doctor

import (
	"fmt"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/shunmei/cc-clip/internal/shim"
	"github.com/shunmei/cc-clip/internal/token"
	"github.com/shunmei/cc-clip/internal/tunnel"
)

func RunRemote(host string, port int) []CheckResult {
	var results []CheckResult

	// Check SSH connectivity
	out, err := remoteExecNoForward(host, "echo ok")
	if err != nil {
		results = append(results, CheckResult{"ssh", false, fmt.Sprintf("cannot connect to %s: %v", host, err)})
		return results
	}
	if strings.TrimSpace(out) != "ok" {
		results = append(results, CheckResult{"ssh", false, fmt.Sprintf("unexpected output: %s", out)})
		return results
	}
	results = append(results, CheckResult{"ssh", true, fmt.Sprintf("connected to %s", host)})

	// Check remote binary
	out, err = remoteExecNoForward(host, remoteBinProbeCommand)
	if err != nil {
		results = append(results, CheckResult{
			"remote-bin",
			false,
			"cc-clip not found at ~/.local/bin/cc-clip or on the login-shell PATH",
		})
	} else {
		results = append(results, CheckResult{"remote-bin", true, strings.TrimSpace(out)})
	}

	// Check shim installation — detect which target (xclip or wl-paste)
	shimTarget := ""
	for _, target := range []string{"xclip", "wl-paste"} {
		out, err = remoteExecNoForward(host, fmt.Sprintf("head -2 ~/.local/bin/%s 2>/dev/null || echo 'not found'", target))
		if err == nil && strings.Contains(out, "cc-clip") {
			shimTarget = target
			break
		}
	}
	if shimTarget != "" {
		results = append(results, CheckResult{"shim", true, fmt.Sprintf("%s shim installed", shimTarget)})
	} else {
		results = append(results, CheckResult{"shim", false, "no cc-clip shim found (checked xclip and wl-paste)"})
	}

	// Check PATH priority for the detected shim target
	checkTarget := "xclip"
	if shimTarget != "" {
		checkTarget = shimTarget
	}
	out, err = resolveInInteractiveShell(host, checkTarget)
	if err == nil && strings.Contains(out, ".local/bin") {
		results = append(results, CheckResult{"path-order", true, fmt.Sprintf("%s resolves to %s", checkTarget, strings.TrimSpace(out))})
	} else {
		results = append(results, CheckResult{"path-order", false, fmt.Sprintf("%s resolves to %s (shim not first)", checkTarget, strings.TrimSpace(out))})
	}

	// Check tunnel from remote side. A TCP-only probe is not enough: a stale
	// sshd forward keeps the port in LISTEN after its session is gone, so the
	// handshake succeeds while nothing reaches the daemon.
	out, err = remoteExecNoForward(host, tunnel.RemoteHealthProbeCommand(port))
	tunnelResult := classifyTunnelCheck(out, err, port)
	if err == nil && tunnel.ClassifyRemoteProbeOutput(out) == tunnel.RemoteTunnelStale {
		// Best-effort: the holder is one of the user's sshd sessions and
		// cannot be found without root any other way (#173).
		sessOut, sessErr := remoteExecNoForward(host, tunnel.RemoteSSHDSessionsCommand())
		if sessErr != nil {
			sessOut = ""
		}
		tunnelResult = withStaleForwardGuidance(tunnelResult, host, port, sessOut)
	}
	results = append(results, tunnelResult)

	// Check token on remote
	out, err = remoteExecNoForward(host, "test -f ~/.cache/cc-clip/session.token && echo 'present' || echo 'missing'")
	results = append(results, classifyRemoteTokenCheck(out, err))

	// Check remote token matches local token
	results = append(results, checkTokenMatch(host)...)

	// Check deploy state file
	results = append(results, checkDeployState(host)...)

	// Check PATH fix (rc file marker)
	results = append(results, checkPathFix(host)...)

	// Notification bridge (#22 P1): four checks that were previously only
	// observable during connect's N-steps.
	out, err = remoteExecNoForward(host, hookScriptProbeCommand)
	results = append(results, classifyHookScriptCheck(out, err))
	out, err = remoteExecNoForward(host, notifyNonceProbeCommand)
	results = append(results, classifyNotifyNonceCheck(out, err))
	out, err = remoteExecNoForward(host, claudeHooksProbeCommand(port))
	results = append(results, classifyClaudeHooksCheck(out, err))
	out, err = remoteExecNoForward(host, codexNotifyProbeCommand)
	results = append(results, classifyCodexNotifyCheck(out, err, port))

	// End-to-end image round-trip (only if tunnel is up)
	if tunnelOK(results) {
		results = append(results, runImageProbe(host, port)...)
	}

	return results
}

// classifyTunnelCheck turns the result of the remote tunnel probe into a
// CheckResult. An SSH transport failure (err != nil) is reported as a distinct
// "check did not run" result so it is not confused with the legitimate
// "check ran and the port is not reachable" outcome.
//
// Only tunnel.RemoteTunnelOK — a cc-clip daemon answering GET /health through
// the forward — counts as OK. Reachable-but-silent and unrecognized output
// both fail closed, so a stale sshd holding the port can no longer be reported
// as a working tunnel.
func classifyTunnelCheck(out string, err error, port int) CheckResult {
	if err != nil {
		return CheckResult{"tunnel", false, fmt.Sprintf("remote check could not run over SSH: %v (%s)", err, strings.TrimSpace(out))}
	}
	state := tunnel.ClassifyRemoteProbeOutput(out)
	return CheckResult{"tunnel", state.Healthy(), state.Summary(port)}
}

// withStaleForwardGuidance appends the user's remote sshd sessions and the
// unprivileged way to end the one holding the port to a stale tunnel result.
func withStaleForwardGuidance(r CheckResult, host string, port int, sessionsOut string) CheckResult {
	// remoteNoForwardArgs never multiplexes, so doctor's own sshd cannot be the
	// session that holds the forward.
	guidance := tunnel.StaleForwardGuidance(host, port, tunnel.ParseSSHDSessions(sessionsOut), true, "      ")
	r.Message += "\n" + strings.Join(guidance, "\n")
	return r
}

// classifyRemoteTokenCheck turns the result of the remote token-presence probe
// into a CheckResult. An SSH transport failure (err != nil) is reported as a
// distinct "check did not run" result rather than the misleading
// "token file missing", which means the check ran and found the file absent.
func classifyRemoteTokenCheck(out string, err error) CheckResult {
	if err != nil {
		return CheckResult{"remote-token", false, fmt.Sprintf("remote check could not run over SSH: %v (%s)", err, strings.TrimSpace(out))}
	}
	if strings.Contains(out, "present") {
		return CheckResult{"remote-token", true, "token file present"}
	}
	return CheckResult{"remote-token", false, "token file missing"}
}

// remoteBinProbeCommand locates and versions the remote cc-clip executable.
//
// Order is deliberate (#111 review): the deployed ~/.local/bin/cc-clip is the
// PRIMARY probe because it is the binary cc-clip itself manages — a PATH-first
// lookup reported "remote-bin OK" for a stale system copy on hosts whose
// actually deployed binary was missing or truncated. The fallback covers
// package-managed hosts (--use-remote-bin, #110) and runs under the user's
// LOGIN shell: every doctor command is wrapped by WrapRemoteShell, whose
// prelude prepends system bin dirs ahead of $PATH, so a plain `command -v`
// here could never see ~/.nix-profile/bin or pipx installs. The candidate is
// taken from the last output line (rc noise prints first) and must itself be
// executable before adoption. The output names the path that answered so the
// operator can tell which binary was probed.
const remoteBinProbeCommand = `bin=""
if [ -x "$HOME/.local/bin/cc-clip" ]; then
    bin="$HOME/.local/bin/cc-clip"
elif [ -n "$SHELL" ] && [ -x "$SHELL" ]; then
    candidate=$("$SHELL" -lc 'command -v cc-clip' 2>/dev/null | tail -n 1)
    if [ -n "$candidate" ] && [ -x "$candidate" ]; then
        bin="$candidate"
    fi
fi
[ -n "$bin" ] || exit 127
printf '%s\n' "$("$bin" version) ($bin)"`

// remoteExecNoForward runs an SSH command without applying RemoteForward from ssh config.
// Doctor checks should inspect the existing tunnel, not compete with it by opening a new one.
// remoteNoForwardArgs builds doctor's ssh argv. ClearAllForwardings keeps the
// user's RemoteForward from being requested, and ControlMaster=no with
// ControlPath=none keeps ssh from reusing an existing master: a reused master
// that already owns the forward would make doctor's own session the port
// holder it reports on (review of #176).
func remoteNoForwardArgs(host, cmdStr string) []string {
	return remoteNoForwardArgsFor(runtime.GOOS, host, cmdStr)
}

// remoteNoForwardArgsFor leaves the multiplexing options out on Windows, where
// OpenSSH has no master to reuse (NewSSHSession never starts one there), so
// they would only add an untested option to every probe (review of #186).
func remoteNoForwardArgsFor(goos, host, cmdStr string) []string {
	args := []string{"-o", "ClearAllForwardings=yes"}
	if goos != "windows" {
		args = append(args, "-o", "ControlMaster=no", "-o", "ControlPath=none")
	}
	return append(args, "--", host, shim.WrapRemoteShell(cmdStr))
}

func remoteExecNoForward(host string, args ...string) (string, error) {
	cmdStr := strings.Join(args, " ")
	cmd := exec.Command("ssh", remoteNoForwardArgs(host, cmdStr)...)
	hideConsoleWindow(cmd)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func resolveInInteractiveShell(host, bin string) (string, error) {
	shellPath, _ := remoteExecNoForward(host, "echo $SHELL")
	shellName := "bash"
	if strings.Contains(shellPath, "zsh") {
		shellName = "zsh"
	}

	out, err := remoteExecNoForward(host, fmt.Sprintf(
		`%s -ic 'echo "%s$(which %s 2>/dev/null || echo "not in PATH")"'`,
		shellName,
		interactiveResolveMarker,
		bin,
	))
	return parseInteractiveResolution(out), err
}

// interactiveResolveMarker prefixes the answer on the same line, so it can be
// told apart from whatever else the interactive shell prints: a TTY-less
// `bash -i` writes job-control warnings to stderr, and rc files may echo to
// stdout (#175). stderr and stdout travel on separate SSH channels, so a
// warning can land anywhere in the captured output, even between two stdout
// lines; one line that carries both marker and answer cannot be split.
const interactiveResolveMarker = "cc-clip-resolved:"

// parseInteractiveResolution returns the answer from the last marker line, or
// the whole trimmed output when the marker never printed (the shell failed to
// start), so the failure stays visible in the doctor message.
func parseInteractiveResolution(out string) string {
	answer, found := "", false
	for _, line := range strings.Split(strings.ReplaceAll(out, "\r", ""), "\n") {
		if i := strings.Index(line, interactiveResolveMarker); i >= 0 {
			answer, found = strings.TrimSpace(line[i+len(interactiveResolveMarker):]), true
		}
	}
	if !found {
		return strings.TrimSpace(out)
	}
	return answer
}

func tunnelOK(results []CheckResult) bool {
	for _, r := range results {
		if r.Name == "tunnel" && r.OK {
			return true
		}
	}
	return false
}

func runImageProbe(host string, port int) []CheckResult {
	// Run the probe FROM the remote host through the tunnel, not from local.
	// This validates the full chain: remote -> tunnel -> daemon.
	cmd := imageProbeCommand(port)
	out, err := remoteExecNoForward(host, cmd)
	return []CheckResult{classifyImageProbe(out, err)}
}

// claudeTargetsBudget is how long Claude Code waits for its
// `xclip -o -t TARGETS` probe before it gives up and reports "No image found".
// The shim spends that time on the tunnel round trips plus /clipboard/type.
const claudeTargetsBudget = 3 * time.Second

// imageProbeSlowAfter leaves headroom under claudeTargetsBudget for the
// shim's own process start-up and TCP probe.
const imageProbeSlowAfter = 2 * time.Second

const imageProbeTimeMarker = "cc-clip-type-seconds:"

func classifyImageProbe(out string, err error) CheckResult {
	if err != nil {
		return CheckResult{"image-probe", false, fmt.Sprintf("remote probe failed: %v (%s)", err, strings.TrimSpace(out))}
	}

	body, elapsed, timed := splitImageProbeTiming(out)
	if timed && elapsed >= imageProbeSlowAfter {
		return CheckResult{"image-probe", false, fmt.Sprintf(
			"clipboard type took %.1fs from the remote; Claude Code abandons its clipboard check after %.0fs and reports \"No image found\" (response: %s)",
			elapsed.Seconds(), claudeTargetsBudget.Seconds(), body)}
	}
	took := ""
	if timed {
		took = fmt.Sprintf(" in %.2fs", elapsed.Seconds())
	}
	if strings.Contains(body, `"type":"image"`) {
		return CheckResult{"image-probe", true, "clipboard has image (verified from remote" + took + ")"}
	}
	if strings.Contains(body, `"type":`) {
		return CheckResult{"image-probe", true, fmt.Sprintf("remote response%s: %s (copy an image to test)", took, body)}
	}
	return CheckResult{"image-probe", false, fmt.Sprintf("unexpected response: %s", body)}
}

// splitImageProbeTiming separates curl's appended timing line from the JSON.
func splitImageProbeTiming(out string) (string, time.Duration, bool) {
	out = strings.TrimSpace(out)
	idx := strings.LastIndex(out, imageProbeTimeMarker)
	if idx < 0 {
		return out, 0, false
	}
	body := strings.TrimSpace(out[:idx])
	secs, err := strconv.ParseFloat(strings.TrimSpace(out[idx+len(imageProbeTimeMarker):]), 64)
	if err != nil || secs < 0 {
		return body, 0, false
	}
	return body, time.Duration(secs * float64(time.Second)), true
}

func imageProbeCommand(port int) string {
	return fmt.Sprintf(
		`TOKEN=$(cat ~/.cache/cc-clip/session.token 2>/dev/null) && `+
			`{ printf 'header = "Authorization: Bearer %%s"\n' "$TOKEN"; `+
			`printf 'header = "User-Agent: cc-clip/0.1"\n'; } | `+
			`curl -sf --max-time 5 -K - `+
			`-w '\n%s%%{time_total}\n' `+
			`"http://127.0.0.1:%d/clipboard/type"`,
		imageProbeTimeMarker, port)
}

// checkTokenMatch verifies the remote token matches the local daemon token.
func checkTokenMatch(host string) []CheckResult {
	localToken, err := token.ReadTokenFile()
	if err != nil {
		return []CheckResult{{"token-match", false, "cannot read local token to compare"}}
	}

	remoteToken, err := remoteExecNoForward(host, "cat ~/.cache/cc-clip/session.token 2>/dev/null")
	if err != nil || strings.TrimSpace(remoteToken) == "" {
		return []CheckResult{{"token-match", false, "cannot read remote token"}}
	}

	if strings.TrimSpace(remoteToken) == localToken {
		return []CheckResult{{"token-match", true, "remote token matches local"}}
	}
	return []CheckResult{{"token-match", false, "remote token differs from local (re-run 'cc-clip connect')"}}
}

// checkDeployState checks if the deploy state file exists on the remote.
func checkDeployState(host string) []CheckResult {
	out, err := remoteExecNoForward(host, "cat ~/.cache/cc-clip/deploy.json 2>/dev/null || echo 'not found'")
	if err != nil || strings.Contains(out, "not found") || strings.TrimSpace(out) == "" {
		return []CheckResult{{"deploy-state", false, "deploy.json not found (deploy state not tracked)"}}
	}

	// Basic validation: check it contains expected fields
	if strings.Contains(out, "binary_hash") {
		return []CheckResult{{"deploy-state", true, "deploy.json present and valid"}}
	}
	return []CheckResult{{"deploy-state", false, "deploy.json exists but may be malformed"}}
}

// checkPathFix verifies the PATH marker block exists in the remote shell rc file.
func checkPathFix(host string) []CheckResult {
	fixed, err := shim.IsPathFixed(host)
	if err != nil {
		return []CheckResult{{"path-fix", false, fmt.Sprintf("cannot check PATH marker: %v", err)}}
	}
	if fixed {
		return []CheckResult{{"path-fix", true, "PATH marker present in shell rc file"}}
	}
	return []CheckResult{{"path-fix", false, "PATH marker not found in shell rc file"}}
}
