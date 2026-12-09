package cli

// Session Manager sessions (roc sandbox ssh, forward, connect) without the aws CLI:
// roc calls StartSession itself and runs AWS's session-manager-plugin, which
// speaks the session's protocol, as the aws CLI does. A plugin on PATH
// wins; otherwise roc installs a pinned build into its own cache folder.

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
)

// pluginVersion is the build roc installs. A new one needs each build's
// checksum: download it from pluginURL and run sha256sum.
const pluginVersion = "1.2.896.0"

const pluginInstallDocs = "https://docs.aws.amazon.com/systems-manager/latest/userguide/session-manager-working-with-install-plugin.html"

// pluginBuild is where a platform's plugin is in AWS's download.
type pluginBuild struct {
	path   string   // under session-manager-downloads/plugin/<version>/
	sha256 string   // of the download
	member []string // the binary's path, through nested archives
}

var pluginBuilds = map[string]pluginBuild{
	"darwin/amd64":  {"mac/sessionmanager-bundle.zip", "66e826fd48a6a6d06ad06b0892805986f7c455295b61974f99cb2a43d29624d7", []string{"sessionmanager-bundle/bin/session-manager-plugin"}},
	"darwin/arm64":  {"mac_arm64/sessionmanager-bundle.zip", "05c5ef53fb262de2fa1b46cf457890ee4152ec1dd8b2fdd94d028fa9b885ff36", []string{"sessionmanager-bundle/bin/session-manager-plugin"}},
	"linux/amd64":   {"ubuntu_64bit/session-manager-plugin.deb", "53f51fcc67314a4bf85888a38a3967cd41f8d0f28a60a9469a63acf935ba713e", []string{"data.tar.gz", "usr/local/sessionmanagerplugin/bin/session-manager-plugin"}},
	"linux/arm64":   {"ubuntu_arm64/session-manager-plugin.deb", "914eeca87b18b55356c58be197080f73742b3ca60d3823f0a45670dc9056aa9c", []string{"data.tar.gz", "usr/local/sessionmanagerplugin/bin/session-manager-plugin"}},
	"windows/amd64": {"windows/SessionManagerPlugin.zip", "b09adc18721b6e7a9888c98cb1a3aa55b681b8f12391fc1a983410cb1163f670", []string{"package.zip", "bin/session-manager-plugin.exe"}},
}

func pluginURL(b pluginBuild) string {
	return "https://s3.amazonaws.com/session-manager-downloads/plugin/" + pluginVersion + "/" + b.path
}

// sessionPlugin finds session-manager-plugin: on PATH, in roc's cache, or
// installed there now.
func sessionPlugin(ctx context.Context, stderr io.Writer) (string, error) {
	// Before 1.2.497.0 the plugin cannot read the session from the
	// environment: roc then uses its own.
	if p, err := exec.LookPath("session-manager-plugin"); err == nil {
		// Aikido false positive: p is the session-manager-plugin found on the user's own PATH.
		// nosec
		if v, err := exec.CommandContext(ctx, p, "--version").Output(); err == nil && !versionBefore(strings.TrimSpace(string(v)), "1.2.497.0") {
			return p, nil
		}
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("session-manager-plugin is not installed and roc has no cache folder for it (%v): install it, %s", err, pluginInstallDocs)
	}
	dir := filepath.Join(cache, "roc", "session-manager-plugin", pluginVersion)
	name := "session-manager-plugin"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	path := filepath.Join(dir, name)
	if _, err := os.Stat(path); err == nil {
		return path, nil
	}
	build, ok := pluginBuilds[runtime.GOOS+"/"+runtime.GOARCH]
	if !ok {
		return "", fmt.Errorf("session-manager-plugin is not installed, and AWS has no build roc can install for %s/%s: install it, %s", runtime.GOOS, runtime.GOARCH, pluginInstallDocs)
	}
	fmt.Fprintf(stderr, "Installing AWS's session-manager-plugin %s in %s...\n", pluginVersion, dir)
	if err := installPlugin(ctx, http.DefaultClient, build, path); err != nil {
		return "", fmt.Errorf("install session-manager-plugin (or install it yourself, %s): %w", pluginInstallDocs, err)
	}
	return path, nil
}

// installPlugin downloads build, checks it against its checksum, and writes
// its binary to path.
func installPlugin(ctx context.Context, client *http.Client, build pluginBuild, path string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, pluginURL(build), nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", pluginURL(build), resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 100<<20))
	if err != nil {
		return err
	}
	return writePlugin(data, build, path)
}

// writePlugin checks data and writes the binary it holds to path, through
// a temporary file so that a concurrent roc never runs half a binary.
func writePlugin(data []byte, build pluginBuild, path string) error {
	if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != build.sha256 {
		return fmt.Errorf("%s: checksum %x, want %s", build.path, sum, build.sha256)
	}
	bin := data
	for i, member := range build.member {
		var err error
		if bin, err = extract(bin, member, i == 0 && strings.HasSuffix(build.path, ".deb")); err != nil {
			return fmt.Errorf("%s: %w", build.path, err)
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".plugin-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(bin); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o755); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// extract reads member out of a zip, a tar.gz or (deb) an ar archive.
func extract(data []byte, member string, deb bool) ([]byte, error) {
	switch {
	case deb:
		return arMember(data, member)
	case bytes.HasPrefix(data, []byte{0x1f, 0x8b}): // gzip: a tar.gz
		gz, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		tr := tar.NewReader(gz)
		for {
			h, err := tr.Next()
			if err != nil {
				return nil, fmt.Errorf("%s not found: %w", member, err)
			}
			if strings.TrimPrefix(h.Name, "./") == member {
				return io.ReadAll(io.LimitReader(tr, 100<<20))
			}
		}
	default:
		zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return nil, err
		}
		f, err := zr.Open(member)
		if err != nil {
			return nil, err
		}
		defer func() { _ = f.Close() }()
		return io.ReadAll(io.LimitReader(f, 100<<20))
	}
}

// arMember reads one member of an ar archive (a .deb).
func arMember(data []byte, member string) ([]byte, error) {
	const magic = "!<arch>\n"
	if !bytes.HasPrefix(data, []byte(magic)) {
		return nil, errors.New("not an ar archive")
	}
	for off := len(magic); off+60 <= len(data); {
		h := data[off : off+60]
		size, err := strconv.Atoi(strings.TrimSpace(string(h[48:58])))
		if err != nil || size < 0 || off+60+size > len(data) {
			return nil, errors.New("corrupt ar archive")
		}
		body := data[off+60 : off+60+size]
		if strings.TrimRight(strings.TrimSpace(string(h[:16])), "/") == member {
			// A gzip member is unpacked by the next step's tar reader.
			return body, nil
		}
		off += 60 + size + size%2
	}
	return nil, fmt.Errorf("%s not found", member)
}

// versionBefore compares dotted versions; one that does not parse counts
// as older.
func versionBefore(v, than string) bool {
	a, b := strings.Split(v, "."), strings.Split(than, ".")
	for i := range b {
		if i >= len(a) {
			return true
		}
		x, err := strconv.Atoi(a[i])
		if err != nil {
			return true
		}
		if y, _ := strconv.Atoi(b[i]); x != y {
			return x < y
		}
	}
	return false
}

// sessionEnvFor is the plugin's environment: roc's own credentials, which
// it uses for the session's later calls, in place of any profile.
func sessionEnvFor(ctx context.Context, cfg aws.Config) ([]string, error) {
	creds, err := cfg.Credentials.Retrieve(ctx)
	if err != nil {
		return nil, err
	}
	env := []string{}
	for _, kv := range os.Environ() {
		switch strings.SplitN(kv, "=", 2)[0] {
		case "AWS_PROFILE", "AWS_DEFAULT_PROFILE", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", pluginResponseEnv:
		default:
			env = append(env, kv)
		}
	}
	env = append(env, "AWS_ACCESS_KEY_ID="+creds.AccessKeyID, "AWS_SECRET_ACCESS_KEY="+creds.SecretAccessKey)
	if creds.SessionToken != "" {
		env = append(env, "AWS_SESSION_TOKEN="+creds.SessionToken)
	}
	return env, nil
}

// pluginResponseEnv carries the session's token to the plugin, which reads
// it there rather than from its arguments, where other users could see it.
const pluginResponseEnv = "AWS_SSM_START_SESSION_RESPONSE"

// ssmSession is one Session Manager session to start.
type ssmSession struct {
	Target       string              `json:"Target"`
	DocumentName string              `json:"DocumentName"`
	Parameters   map[string][]string `json:"Parameters,omitempty"`
}

// startSSMSession starts s with cfg's credentials and hands the terminal to
// the plugin. On Unix the plugin replaces roc. syscall.Exec is unsupported
// on Windows, so there roc runs the plugin as a child attached to the
// console and waits for it; Ctrl-C then reaches the session, not roc.
func startSSMSession(ctx context.Context, cfg aws.Config, plugin string, s ssmSession) error {
	env, err := sessionEnvFor(ctx, cfg)
	if err != nil {
		return err
	}
	client := ssm.NewFromConfig(cfg)
	endpoint, err := ssm.NewDefaultEndpointResolverV2().ResolveEndpoint(ctx, ssm.EndpointParameters{Region: aws.String(cfg.Region)})
	if err != nil {
		return err
	}
	out, err := client.StartSession(ctx, &ssm.StartSessionInput{Target: aws.String(s.Target), DocumentName: aws.String(s.DocumentName), Parameters: s.Parameters})
	if err != nil {
		return err
	}
	response, _ := json.Marshal(map[string]string{"SessionId": aws.ToString(out.SessionId), "TokenValue": aws.ToString(out.TokenValue), "StreamUrl": aws.ToString(out.StreamUrl)})
	request, _ := json.Marshal(s)
	env = append(env, pluginResponseEnv+"="+string(response))
	args := []string{filepath.Base(plugin), pluginResponseEnv, cfg.Region, "StartSession", "", string(request), endpoint.URI.String()}

	if runtime.GOOS != "windows" {
		err = syscall.Exec(plugin, args, env)
	} else {
		// The console sends Ctrl-C to roc as well as to the session. Without
		// a registered handler, Windows ends roc and orphans the session.
		interrupts := make(chan os.Signal, 1)
		signal.Notify(interrupts, os.Interrupt)
		defer signal.Stop(interrupts)
		// Aikido false positive: plugin is session-manager-plugin from the user's PATH or roc's checksum-verified download, with no shell.
		// nosec
		child := exec.Command(plugin, args[1:]...)
		child.Env = env
		child.Stdin, child.Stdout, child.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err = child.Run(); err == nil {
			return nil
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) { // the session ran
			return fmt.Errorf("session-manager-plugin: %w", err)
		}
	}
	// The plugin never ran: end the session rather than leave it open on
	// the instance until it times out.
	_, _ = client.TerminateSession(context.WithoutCancel(ctx), &ssm.TerminateSessionInput{SessionId: out.SessionId})
	return fmt.Errorf("run %s: %w", plugin, err)
}
