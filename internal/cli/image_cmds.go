package cli

// roc stack images: a v4 stack's Lambda MicroVM images (family=microvm jobs pick
// one with image=<name>). roc uploads a directory with a Dockerfile to the
// stack bucket and defines the image through the sandbox API; runs-ond
// builds it, with the RunsOn layer appended (pkg/sandbox/microvm/build.go
// and docs/v4/ARCHITECTURE.md, "Lambda MicroVMs", in the monorepo).

import (
	"archive/zip"
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/spf13/cobra"
)

// imageName and imageSizes match the v4 /v1/images API contract.
var imageName = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)

const maxImageName = 24

var imageSizes = []string{"512mb", "1gb", "2gb", "4gb", "8gb"}

var imageSizeOrder = map[string]int{
	"512mb": 512,
	"1gb":   1024,
	"2gb":   2048,
	"4gb":   4096,
	"8gb":   8192,
}

// maxImageSource is runs-ond's limit on a source zip (microvm.maxSource).
const maxImageSource = 256 << 20

// optionalTime decodes an RFC3339 timestamp, treating "" and null as nil
// (sandbox_api.py returns null for an unbuilt built-in image).
type optionalTime struct {
	*time.Time
}

func (t *optionalTime) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if s == "" || s == "null" || s == `""` {
		t.Time = nil
		return nil
	}
	var parsed time.Time
	if err := json.Unmarshal(b, &parsed); err != nil {
		return err
	}
	t.Time = &parsed
	return nil
}

func (t optionalTime) MarshalJSON() ([]byte, error) {
	if t.Time == nil {
		return []byte("null"), nil
	}
	return json.Marshal(t.Time)
}

func validateImageArg(name string, allowBuiltin bool) error {
	if name == "built-in" {
		if allowBuiltin {
			return nil
		}
		return usageError("NAME: %q is reserved for the stack's own built-in image", name)
	}
	if len(name) > maxImageName || !imageName.MatchString(name) {
		return usageError("NAME: lowercase letters, digits and dashes, at most %d, starting with a letter", maxImageName)
	}
	return nil
}

// imageView is an image as the v4 /v1/images API shows it.
type imageView struct {
	Name      string       `json:"name"`
	Builtin   bool         `json:"builtin,omitempty"`
	Owner     string       `json:"owner,omitempty"`
	Source    string       `json:"source,omitempty"`
	Sizes     []string     `json:"sizes"`
	CreatedAt optionalTime `json:"created_at,omitempty"`
	UpdatedAt optionalTime `json:"updated_at,omitempty"`
	Updated   optionalTime `json:"updated,omitempty"` // legacy stack fallback
	Status    string       `json:"status"`            // queued, building, ready, failed, deleting, deleted
	State     *struct {
		Source string `json:"source,omitempty"`
		Sizes  map[string]struct {
			State   string `json:"state"`
			Version string `json:"version,omitempty"`
			Error   string `json:"error,omitempty"`
		} `json:"sizes"`
	} `json:"state,omitempty"`
}

func (im imageView) updatedTime() *time.Time {
	if im.UpdatedAt.Time != nil {
		return im.UpdatedAt.Time
	}
	return im.Updated.Time
}

func (im imageView) label() string {
	if im.Builtin {
		return "built-in"
	}
	return im.Name
}

// sizesOf lists an image's sizes with their states: "512mb ready, 2gb building".
func (im imageView) sizesOf() string {
	var out []string
	for _, sz := range im.Sizes {
		st := ""
		if im.State != nil {
			st = im.State.Sizes[sz].State
		}
		if st == "" || im.Status == "queued" {
			out = append(out, sz)
			continue
		}
		out = append(out, sz+" "+st)
	}
	return strings.Join(out, ", ")
}

func NewImagesCmd(stack *Stack) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "images",
		Aliases: []string{"image"},
		Short:   "Build and manage Lambda MicroVM images on a v4 stack (backend=lambda/size=2gb/image=<name>)",
	}
	cmd.AddCommand(newImageBuildCmd(stack), newImageLsCmd(stack), newImageInfoCmd(stack), newImageRmCmd(stack))
	return cmd
}

// operatorStack loads the stack as its operator role, unless --role names
// one, or --no-assume-role keeps the caller's credentials (which hold the
// command's rights themselves): only that role defines and deletes images.
func operatorStack(stack *Stack, cmd *cobra.Command) (*v4Stack, error) {
	if f := cmd.Flag("role"); f != nil && !f.Changed {
		if err := f.Value.Set("operator"); err != nil {
			return nil, err
		}
	}
	return stack.v4(cmd, sandboxRef{})
}

func newImageBuildCmd(stack *Stack) *cobra.Command {
	var sizes []string
	var noWait bool
	var force bool
	cmd := &cobra.Command{
		Use:   "build NAME DIR",
		Short: "Upload DIR (a Dockerfile and its context) and build it as MicroVM image NAME, in each size",
		Long: `Upload DIR (a Dockerfile at its root and the files it copies) and build it
as the MicroVM image NAME, one Lambda image per size (512mb, 1gb, 2gb, 4gb, 8gb).
RunsOn appends its layer to the Dockerfile: Docker, the runner, sandboxd. The
base image must be apt or dnf based (Ubuntu, Debian, Amazon Linux, Fedora).

Jobs use it with backend=lambda/size=2gb/image=NAME (or another size);
roc stack images build again replaces it (running MicroVMs keep the version they
started on). A build that fails is not retried until DIR changes unless
--force is passed. CI jobs run images with their secrets, so only the stack's
operator role defines and deletes them: roc assumes it unless --role says
otherwise.`,
		Example: `  roc stack images build py ./images/py
  roc stack images build py ./images/py --size 512mb,2gb`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, dir := args[0], args[1]
			if err := validateImageArg(name, false); err != nil {
				return err
			}
			normalized := make([]string, 0, len(sizes))
			for _, raw := range sizes {
				sz := strings.ToLower(strings.TrimSpace(raw))
				if _, ok := imageSizeOrder[sz]; !ok {
					return usageError("--size %q: want one of %s", raw, strings.Join(imageSizes, ", "))
				}
				normalized = append(normalized, sz)
			}
			if len(normalized) == 0 {
				return usageError("--size: at least one of %s is required", strings.Join(imageSizes, ", "))
			}
			slices.SortFunc(normalized, func(a, b string) int { return imageSizeOrder[a] - imageSizeOrder[b] })
			normalized = slices.Compact(normalized)
			body, err := zipImageSource(dir)
			if err != nil {
				return err
			}
			v, err := operatorStack(stack, cmd)
			if err != nil {
				return err
			}
			ctx, stderr := cmd.Context(), cmd.ErrOrStderr()
			sum := sha256.Sum256(body)
			key := "microvm/sources/" + name + "/" + hex.EncodeToString(sum[:]) + ".zip"
			fmt.Fprintf(stderr, "Uploading %s (%s)...\n", dir, humanBytes(len(body)))
			if _, err := s3.NewFromConfig(v.cfg).PutObject(ctx, &s3.PutObjectInput{
				Bucket: aws.String(v.Bucket), Key: aws.String(key), Body: bytes.NewReader(body),
			}); err != nil {
				return fmt.Errorf("upload s3://%s/%s: %w", v.Bucket, key, err)
			}
			payload := map[string]any{"name": name, "source": key, "sizes": normalized}
			if force {
				payload["force"] = true
			}
			var im imageView
			if err := v.call(ctx, "POST", "/v1/images", payload, &im); err != nil {
				return err
			}
			if !noWait {
				if im, err = v.waitImage(cmd, name, key); err != nil {
					return err
				}
			}
			if wantJSON(cmd) {
				if err := printJSON(cmd.OutOrStdout(), im); err != nil {
					return err
				}
			} else {
				fmt.Fprintf(cmd.OutOrStdout(), "%s   %s   %s\n", name, im.Status, im.sizesOf())
			}
			if im.Status == "failed" {
				return &ExitError{Code: 1, Err: errors.New(imageErrors(im))}
			}
			return nil
		},
	}
	cmd.Flags().StringSliceVar(&sizes, "size", []string{"2gb"}, "Lambda MicroVM sizes (comma-separated or repeatable): "+strings.Join(imageSizes, ", "))
	cmd.Flags().BoolVar(&noWait, "no-wait", false, "Return once the build is queued")
	cmd.Flags().BoolVar(&force, "force", false, "Rebuild even if DIR has not changed since the last build")
	cmd.Flags().Bool("json", false, "Print JSON (the default when stdout is not a terminal)")
	return cmd
}

// waitImage polls an image until runs-ond has built (or failed) the source
// at key. Builds take a few minutes.
func (v *v4Stack) waitImage(cmd *cobra.Command, name, key string) (imageView, error) {
	ctx, stderr := cmd.Context(), cmd.ErrOrStderr()
	start, last := time.Now(), ""
	for {
		var im imageView
		if err := v.call(ctx, "GET", "/v1/images/"+name, nil, &im); err != nil {
			return im, err
		}
		done := im.State != nil && im.State.Source == key && (im.Status == "ready" || im.Status == "failed")
		if line := im.Status + " " + im.sizesOf(); line != last || done {
			fmt.Fprintf(stderr, "%5s  %s: %s\n", time.Since(start).Round(time.Second), im.Status, im.sizesOf())
			last = line
		}
		if done || im.Status == "deleting" || im.Status == "deleted" {
			return im, nil
		}
		select {
		case <-ctx.Done():
			return im, ctx.Err()
		case <-time.After(10 * time.Second):
		}
	}
}

func imageErrors(im imageView) string {
	var out []string
	if im.State != nil {
		for _, sz := range im.Sizes {
			if st := im.State.Sizes[sz]; st.Error != "" {
				out = append(out, fmt.Sprintf("%s: %s", sz, st.Error))
			}
		}
	}
	if len(out) == 0 {
		return "the build failed"
	}
	return "the build failed: " + strings.Join(out, "; ")
}

func newImageLsCmd(stack *Stack) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List the stack's MicroVM images, the built-in one first",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			v, err := stack.v4(cmd, sandboxRef{})
			if err != nil {
				return err
			}
			var list struct {
				Images []imageView `json:"images"`
			}
			if err := v.call(cmd.Context(), "GET", "/v1/images", nil, &list); err != nil {
				return err
			}
			if wantJSON(cmd) {
				return printJSON(cmd.OutOrStdout(), list)
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 3, ' ', 0)
			fmt.Fprintln(tw, "NAME\tSTATUS\tSIZES\tUPDATED\tBY")
			for _, im := range list.Images {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", im.label(), im.Status, im.sizesOf(), age(im.updatedTime()), ownerName(im.Owner))
			}
			return tw.Flush()
		},
	}
	cmd.Flags().Bool("json", false, "Print JSON (the default when stdout is not a terminal)")
	return cmd
}

func printImageInfo(w io.Writer, stackName, bucket string, im imageView) {
	if im.Builtin {
		fmt.Fprintf(w, "Image:    built-in (the stack's own, built by runs-ond)\nStatus:   %s\n", im.Status)
		if a := age(im.updatedTime()); a != "" {
			fmt.Fprintf(w, "Updated:  %s ago\n", a)
		}
		fmt.Fprintln(w, "Label:    backend=lambda/size=2gb")
	} else {
		fmt.Fprintf(w, "Image:    %s\nStatus:   %s\nSource:   s3://%s/%s\n", im.Name, im.Status, bucket, im.Source)
		if a := age(im.updatedTime()); a != "" {
			if by := ownerName(im.Owner); by != "" {
				fmt.Fprintf(w, "Updated:  %s ago by %s\n", a, by)
			} else {
				fmt.Fprintf(w, "Updated:  %s ago\n", a)
			}
		}
		fmt.Fprintf(w, "Label:    backend=lambda/size=2gb/image=%s\n", im.Name)
	}
	if im.State != nil {
		for _, k := range sortedKeys(im.State.Sizes) {
			st := im.State.Sizes[k]
			fmt.Fprintf(w, "  %6s  %-9s %s %s\n", k, st.State, st.Version, st.Error)
		}
	}
	fmt.Fprintf(w, "Build logs: /runs-on/%s/microvm-images\n", stackName)
}

func newImageInfoCmd(stack *Stack) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "info NAME",
		Short: "Show a MicroVM image (built-in is the stack's own): each size's state and version, and why a build failed",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateImageArg(args[0], true); err != nil {
				return err
			}
			v, err := stack.v4(cmd, sandboxRef{})
			if err != nil {
				return err
			}
			var im imageView
			if err := v.call(cmd.Context(), "GET", "/v1/images/"+url.PathEscape(args[0]), nil, &im); err != nil {
				return err
			}
			if wantJSON(cmd) {
				return printJSON(cmd.OutOrStdout(), im)
			}
			printImageInfo(cmd.OutOrStdout(), v.Name, v.Bucket, im)
			return nil
		},
	}
	cmd.Flags().Bool("json", false, "Print JSON (the default when stdout is not a terminal)")
	return cmd
}

func newImageRmCmd(stack *Stack) *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:     "rm NAME",
		Aliases: []string{"delete"},
		Short:   "Delete a MicroVM image: jobs asking for it are refused, running MicroVMs finish",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateImageArg(args[0], false); err != nil {
				return err
			}
			v, err := operatorStack(stack, cmd)
			if err != nil {
				return err
			}
			if !yes {
				if !isTerminal(os.Stdin) {
					return usageError("pass --yes to delete without a terminal")
				}
				fmt.Fprintf(cmd.ErrOrStderr(), "Delete MicroVM image %s of stack %s? [y/N] ", args[0], v.Name)
				line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
				if a := strings.ToLower(strings.TrimSpace(line)); a != "y" && a != "yes" {
					return errors.New("not deleted")
				}
			}
			var im imageView
			if err := v.call(cmd.Context(), "DELETE", "/v1/images/"+url.PathEscape(args[0]), nil, &im); err != nil {
				return err
			}
			if wantJSON(cmd) {
				return printJSON(cmd.OutOrStdout(), im)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s   %s\n", args[0], im.Status)
			return nil
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "Do not ask for confirmation")
	cmd.Flags().Bool("json", false, "Print JSON (the default when stdout is not a terminal)")
	return cmd
}

// zipImageSource zips a build context: its regular files, .git left out,
// the same bytes for the same files (so an unchanged directory is the same
// source, which runs-ond does not build again).
func zipImageSource(dir string) ([]byte, error) {
	if st, err := os.Stat(filepath.Join(dir, "Dockerfile")); err != nil || !st.Mode().IsRegular() {
		return nil, usageError("%s: no Dockerfile at its root", dir)
	}
	files := map[string]string{} // zip name -> path
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == ".git" {
			return filepath.SkipDir
		}
		if !d.Type().IsRegular() {
			return nil // directories, symlinks, sockets
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		files[filepath.ToSlash(rel)] = path
		return nil
	})
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, n := range names {
		st, err := os.Stat(files[n])
		if err != nil {
			return nil, err
		}
		h := &zip.FileHeader{Name: n, Method: zip.Deflate, Modified: time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)}
		h.SetMode(st.Mode().Perm() | 0o444)
		w, err := zw.CreateHeader(h)
		if err != nil {
			return nil, err
		}
		f, err := os.Open(files[n])
		if err != nil {
			return nil, err
		}
		_, err = io.Copy(w, f)
		_ = f.Close()
		if err != nil {
			return nil, err
		}
		if buf.Len() > maxImageSource {
			return nil, fmt.Errorf("%s: over %d MiB zipped", dir, maxImageSource>>20)
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	if buf.Len() > maxImageSource {
		return nil, fmt.Errorf("%s: over %d MiB zipped", dir, maxImageSource>>20)
	}
	return buf.Bytes(), nil
}

func humanBytes(n int) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		ai, aok := imageSizeOrder[keys[i]]
		bi, bok := imageSizeOrder[keys[j]]
		if aok && bok {
			return ai < bi
		}
		a, _ := strconv.Atoi(keys[i])
		b, _ := strconv.Atoi(keys[j])
		if a != b {
			return a < b
		}
		return keys[i] < keys[j]
	})
	return keys
}
