package cli

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/spf13/cobra"
)

// hubctl pod cp (spec 13 §10.5): tar over the piped exec (P2-0). The pod's
// login shell reads its script from stdin, and stdout and stderr arrive
// merged. So the script prints a marker line once the tar is about to run:
// hubctl drops everything before it (profile noise), and for an upload sends
// the tar stream only after it, so a shell that reads stdin in blocks (ash)
// cannot swallow tar data. The remote tar is pod tools' busybox, else the
// image's tar; with neither the script exits 3.

const (
	cpNoTarExit    = 3
	cpNoSourceExit = 4
	cpMaxPreamble  = 1 << 20 // output allowed before the marker
	cpMaxErrOutput = 64 << 10
)

// cpFindTar sets T to the pod's tar command or exits 3; cpFindTarHead
// also sets H to its head (uploads read exactly the tar's size with it).
const (
	cpFindTar = "if [ -x /hub/bin/busybox ]; then T='/hub/bin/busybox tar'; " +
		"elif command -v tar >/dev/null 2>&1; then T=tar; else exit 3; fi\n"
	cpFindTarHead = "if [ -x /hub/bin/busybox ]; then T='/hub/bin/busybox tar'; H='/hub/bin/busybox head'; " +
		"elif command -v tar >/dev/null 2>&1 && command -v head >/dev/null 2>&1; then T=tar; H=head; else exit 3; fi\n"
)

// cpEOFDelay bounds how long stdin stays open once everything is sent.
// Stdin is closed only after the process ends: closing it while bytes are
// still on their way can drop them (the e2e's busybox tar saw "short read"),
// so no script depends on EOF. The delay only turns lost data into an error
// instead of a hang.
var cpEOFDelay = 30 * time.Second

// sq quotes v for sh in single quotes, always.
func sq(v string) string { return "'" + strings.ReplaceAll(v, "'", `'\''`) + "'" }

// cpArg is one side of a copy: a local path, or <pod>:<path>.
type cpArg struct {
	pod, path string
	remote    bool
}

// parseCpArg treats "x:y" as remote when x has no path separator and, on
// Windows, is not a drive letter (C:\data).
func parseCpArg(s string) cpArg {
	i := strings.Index(s, ":")
	if i <= 0 {
		return cpArg{path: s}
	}
	pre := s[:i]
	if strings.ContainsAny(pre, `/\`) || (runtime.GOOS == "windows" && len(pre) == 1) {
		return cpArg{path: s}
	}
	return cpArg{pod: pre, path: s[i+1:], remote: true}
}

func (a *app) newPodCpCmd() *cobra.Command {
	var verbose bool
	cmd := &cobra.Command{
		Use:   "cp <local> <pod>:<path> | <pod>:<path> <local>",
		Short: "Copy files or directories to or from a running GPU pod",
		Long: "Copies a file or directory through the hub with tar (no inbound ports). Like kubectl cp: copying\n" +
			"a to <pod>:/x/ or to an existing directory /x gives /x/a; to <pod>:/x/b gives /x/b. The same holds\n" +
			"for the local side of a download. Pod paths are relative to the pod's working directory.\n" +
			"The pod needs tar: pod tools (when the hub has them) or the image's own. Symlinks are copied as\n" +
			"links; a download refuses entries that would land outside the destination.",
		Example: "  hubctl pod cp ./data my-pod:/workspace/\n" +
			"  hubctl pod cp my-pod:/workspace/results ./results",
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			src, dst := parseCpArg(args[0]), parseCpArg(args[1])
			if src.remote == dst.remote {
				return errors.New("give exactly one side as <pod>:<path>: hubctl pod cp <local> <pod>:<path>, or hubctl pod cp <pod>:<path> <local>")
			}
			r := src
			if dst.remote {
				r = dst
			}
			if r.path == "" {
				return fmt.Errorf("give a path in the pod: %s:<path>", r.pod)
			}
			c, _, err := a.client()
			if err != nil {
				return err
			}
			p, err := runningPod(cmd.Context(), c, r.pod)
			if err != nil {
				return err
			}
			list := io.Discard
			if verbose {
				list = cmd.OutOrStdout()
			}
			if dst.remote {
				return cpUpload(cmd.Context(), c, p, src.path, dst.path, list, cmd.ErrOrStderr())
			}
			return cpDownload(cmd.Context(), c, p, src.path, dst.path, list, cmd.ErrOrStderr())
		},
	}
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "print each file copied")
	return cmd
}

func cpNonce() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// markerWriter holds output until the line "hubcp-<nonce>-<word>", then
// passes the rest to next. ready is closed when the marker is seen.
type markerWriter struct {
	marker []byte
	next   io.Writer
	pre    []byte
	word   string
	found  bool
	ready  chan struct{}
}

func newMarkerWriter(nonce string, next io.Writer) *markerWriter {
	return &markerWriter{marker: []byte("hubcp-" + nonce + "-"), next: next, ready: make(chan struct{})}
}

func (m *markerWriter) Write(b []byte) (int, error) {
	if m.found {
		return m.next.Write(b)
	}
	m.pre = append(m.pre, b...)
	i := bytes.Index(m.pre, m.marker)
	if i < 0 {
		if len(m.pre) > cpMaxPreamble {
			return 0, errors.New("the pod's shell printed too much before the copy started")
		}
		return len(b), nil
	}
	nl := bytes.IndexByte(m.pre[i:], '\n')
	if nl < 0 {
		return len(b), nil
	}
	m.word = string(m.pre[i+len(m.marker) : i+nl])
	rest := m.pre[i+nl+1:]
	m.pre = m.pre[:i]
	m.found = true
	close(m.ready)
	if len(rest) > 0 {
		if _, err := m.next.Write(rest); err != nil {
			return 0, err
		}
	}
	return len(b), nil
}

// preamble is the output before the marker, for error messages.
func (m *markerWriter) preamble() string {
	s := strings.TrimSpace(string(m.pre))
	if len(s) > cpMaxErrOutput {
		s = s[len(s)-cpMaxErrOutput:]
	}
	return s
}

// cappedBuffer keeps the first max bytes written to it.
type cappedBuffer struct {
	bytes.Buffer
	max int
}

func (c *cappedBuffer) Write(b []byte) (int, error) {
	if room := c.max - c.Len(); room > 0 {
		c.Buffer.Write(b[:min(len(b), room)])
	}
	return len(b), nil
}

// cpRemoteError turns a failed exec into a message.
func cpRemoteError(p api.Pod, err error, output string, stderr io.Writer, what string) error {
	var exit *ExitError
	if !errors.As(err, &exit) {
		return err
	}
	if exit.Code == cpNoTarExit {
		return fmt.Errorf("no tar in pod %s: use an image with tar, or turn on pod tools (HUB_POD_TOOLS_IMAGE, ask the admin)", p.Name)
	}
	if output != "" {
		printf(stderr, "%s\n", output)
	}
	return fmt.Errorf("%s pod %s failed (exit status %d)", what, p.Name, exit.Code)
}

// ---- upload ----

// cpStdin sends the script and, for an upload (ready set), waits for the
// marker and sends the tar. Then it holds stdin open until done (the exec
// ended), at most cpEOFDelay.
type cpStdin struct {
	script  *strings.Reader
	ready   <-chan struct{} // nil: nothing after the script
	data    func() io.Reader
	done    <-chan struct{}
	r       io.Reader
	drained bool
}

func (s *cpStdin) Read(b []byte) (int, error) {
	if s.script.Len() > 0 {
		return s.script.Read(b)
	}
	if s.ready != nil && s.r == nil && !s.drained {
		select {
		case <-s.ready:
			s.r = s.data()
		case <-s.done:
			return 0, io.EOF
		}
	}
	if s.r != nil && !s.drained {
		n, err := s.r.Read(b)
		if !errors.Is(err, io.EOF) {
			return n, err
		}
		s.drained = true
		if n > 0 {
			return n, nil
		}
	}
	t := time.NewTimer(cpEOFDelay)
	defer t.Stop()
	select {
	case <-s.done:
	case <-t.C:
	}
	return 0, io.EOF
}

// cpUploadScript extracts the tar into the right place. "into": the tar's
// top entry keeps the local name (sizeInto bytes); "as": it is named after
// the pod path (sizeAs bytes).
func cpUploadScript(nonce, remote string, sizeInto, sizeAs int64) string {
	mark := func(word string, size int64) string {
		return "printf 'hubcp-%s-%s\\n' " + nonce + " " + word + " && N=" + strconv.FormatInt(size, 10)
	}
	var line string
	clean := path.Clean(remote)
	if strings.HasSuffix(remote, "/") || clean == "." || clean == "/" {
		line = "mkdir -p " + sq(clean) + " && cd " + sq(clean) + " && " + mark("into", sizeInto)
	} else {
		line = "if [ -d " + sq(clean) + " ]; then cd " + sq(clean) + " && " + mark("into", sizeInto) +
			"; else mkdir -p " + sq(path.Dir(clean)) + " && cd " + sq(path.Dir(clean)) + " && " + mark("as", sizeAs) + "; fi"
	}
	// head reads exactly the tar's bytes, so tar ends without waiting for
	// EOF. The exit on the same line ends the shell after the pipeline (or
	// a failed setup, before any data is sent): it must never read on into
	// the tar data and run file bytes as commands.
	return cpFindTarHead + line + " && $H -c $N | $T xf - 2>&1; exit $?\n"
}

// tarSize is the size of writeTar's output for src named name, without
// reading file contents.
func tarSize(src, name string) (int64, error) {
	var cw countWriter
	err := writeTar(&cw, src, name, io.Discard, io.Discard, true)
	return cw.n, err
}

type countWriter struct{ n int64 }

func (c *countWriter) Write(b []byte) (int, error) { c.n += int64(len(b)); return len(b), nil }

// exactWriter passes on exactly left bytes and fails on more: the pod reads
// exactly the counted size.
type exactWriter struct {
	w    io.Writer
	left int64
}

var errCpChanged = errors.New("the files changed while they were copied: try again")

func (e *exactWriter) Write(b []byte) (int, error) {
	if int64(len(b)) > e.left {
		return 0, errCpChanged
	}
	n, err := e.w.Write(b)
	e.left -= int64(n)
	return n, err
}

type zeroReader struct{}

func (zeroReader) Read(b []byte) (int, error) { clear(b); return len(b), nil }

func cpUpload(ctx context.Context, c *Client, p api.Pod, local, remote string, list, stderr io.Writer) error {
	src, err := filepath.EvalSymlinks(local)
	if err != nil {
		return fmt.Errorf("cannot read %s: %w", local, err)
	}
	if _, err := os.Lstat(src); err != nil {
		return err
	}
	intoName, asName := filepath.Base(src), path.Base(path.Clean(remote))
	sizeInto, err := tarSize(src, intoName)
	if err != nil {
		return err
	}
	sizeAs := sizeInto
	if asName != intoName {
		if sizeAs, err = tarSize(src, asName); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	nonce := cpNonce()
	var out cappedBuffer
	out.max = cpMaxErrOutput
	mw := newMarkerWriter(nonce, &out)
	done := make(chan struct{})
	pr, pw := io.Pipe()
	var (
		mu       sync.Mutex
		ended    bool
		built    chan error // set when the tar writer started
		buildErr error
	)
	in := &cpStdin{script: strings.NewReader(cpUploadScript(nonce, remote, sizeInto, sizeAs)), ready: mw.ready, done: done,
		data: func() io.Reader {
			mu.Lock()
			defer mu.Unlock()
			if ended {
				return strings.NewReader("")
			}
			name, size := intoName, sizeInto
			if mw.word == "as" {
				name, size = asName, sizeAs
			}
			built = make(chan error, 1)
			go func(res chan<- error) {
				ew := &exactWriter{w: pw, left: size}
				err := writeTar(ew, src, name, list, stderr, false)
				if err == nil && ew.left != 0 {
					err = errCpChanged
				}
				_ = pw.CloseWithError(err) // nil: EOF
				if err != nil {
					cancel() // the pod's tar would wait for more input
				}
				res <- err
			}(built)
			return pr
		}}
	err = runExec(ctx, c, p, in, mw, mw)
	close(done)
	_ = pr.CloseWithError(errors.New("copy ended"))
	mu.Lock()
	ended = true
	res := built
	mu.Unlock()
	if res != nil {
		buildErr = <-res
	}
	switch {
	case buildErr != nil:
		return buildErr
	case ctx.Err() != nil:
		return ctx.Err()
	case err != nil:
		msg := mw.preamble()
		if mw.found {
			msg = strings.TrimSpace(out.String())
		}
		return cpRemoteError(p, err, msg, stderr, "copy to")
	case !mw.found:
		return fmt.Errorf("pod %s did not start the copy", p.Name)
	}
	return nil
}

// writeTar writes src as a tar whose top entry is name: regular files,
// directories and symlinks, with mode bits but no owners. sizeOnly writes
// zeros instead of file contents (for tarSize).
func writeTar(w io.Writer, src, name string, list, stderr io.Writer, sizeOnly bool) error {
	tw := tar.NewWriter(w)
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		entry := path.Join(name, filepath.ToSlash(rel))
		link := ""
		switch m := info.Mode(); {
		case m.IsRegular(), m.IsDir():
		case m&fs.ModeSymlink != 0:
			if link, err = os.Readlink(p); err != nil {
				return err
			}
			link = filepath.ToSlash(link)
		default:
			printf(stderr, "skipping %s: not a file, directory or symlink\n", p)
			return nil
		}
		hdr, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return err
		}
		hdr.Name = entry
		if info.IsDir() {
			hdr.Name += "/"
		}
		hdr.Uid, hdr.Gid, hdr.Uname, hdr.Gname = 0, 0, "", ""
		hdr.ModTime = info.ModTime().Truncate(time.Second)
		hdr.AccessTime, hdr.ChangeTime = time.Time{}, time.Time{}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		printf(list, "%s\n", p)
		if !info.Mode().IsRegular() {
			return nil
		}
		if sizeOnly {
			_, err := io.CopyN(tw, zeroReader{}, hdr.Size)
			return err
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		_, err = io.Copy(tw, f)
		return err
	})
	if err != nil {
		return err
	}
	return tw.Close()
}

// ---- download ----

// cpUnsafeError is a tar entry hubctl refuses to extract.
type cpUnsafeError struct{ entry, why string }

func (e *cpUnsafeError) Error() string {
	return fmt.Sprintf("refusing tar entry %q from the pod: %s", e.entry, e.why)
}

func cpErrFile(nonce string) string { return `"${TMPDIR:-/tmp}/.hubcp-` + nonce + `.err"` }

func cpDownloadScript(nonce, dir, base string) string {
	ef := cpErrFile(nonce)
	return cpFindTar +
		"cd " + sq(dir) + " && { [ -e " + sq(base) + " ] || [ -L " + sq(base) + " ] || { echo " +
		sq("no such file or directory: "+path.Join(dir, base)) + "; exit 4; }; } && " +
		"printf 'hubcp-%s-%s\\n' " + nonce + " go && $T cf - " + sq(base) + " 2>" + ef + " && rm -f " + ef + "; exit $?\n"
}

func cpDownload(ctx context.Context, c *Client, p api.Pod, remote, local string, list, stderr io.Writer) error {
	clean := path.Clean(remote)
	dir, base := path.Dir(clean), path.Base(clean)
	if base == "." || base == "/" || base == ".." {
		return fmt.Errorf("name the file or directory to copy, e.g. %s:/workspace/results", p.Name)
	}
	// kubectl cp naming: into an existing directory, else as that name.
	var into, top string
	if fi, err := os.Stat(local); err == nil && fi.IsDir() {
		into, top = local, base
	} else {
		into, top = filepath.Dir(local), filepath.Base(local)
		if fi, err := os.Stat(into); err != nil || !fi.IsDir() {
			return fmt.Errorf("local directory %s does not exist", into)
		}
	}
	nonce := cpNonce()
	pr, pw := io.Pipe()
	mw := newMarkerWriter(nonce, pw)
	exErr := make(chan error, 1)
	go func() {
		err := extractTar(pr, into, base, top, list)
		if err != nil {
			_ = pr.CloseWithError(err)
		} else {
			_, _ = io.Copy(io.Discard, pr)
		}
		exErr <- err
	}()
	done := make(chan struct{})
	err := runExec(ctx, c, p, &cpStdin{script: strings.NewReader(cpDownloadScript(nonce, dir, base)), done: done}, mw, mw)
	close(done)
	_ = pw.CloseWithError(err)
	xerr := <-exErr
	var unsafe *cpUnsafeError
	switch {
	case errors.As(xerr, &unsafe):
		return xerr
	case ctx.Err() != nil:
		return ctx.Err()
	case err != nil && !mw.found:
		var exit *ExitError
		if errors.As(err, &exit) && exit.Code == cpNoSourceExit {
			return fmt.Errorf("pod %s: %s", p.Name, lastLine(mw.preamble()))
		}
		return cpRemoteError(p, err, mw.preamble(), stderr, "copy from")
	case err != nil:
		return cpRemoteError(p, err, cpReadErrFile(ctx, c, p, nonce), stderr, "copy from")
	case !mw.found:
		return fmt.Errorf("pod %s did not start the copy", p.Name)
	}
	return xerr
}

func lastLine(s string) string {
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		return s[i+1:]
	}
	return s
}

// cpReadErrFile prints and removes the remote tar's stderr file, in a second
// exec (the first one's stdout was the tar stream).
func cpReadErrFile(ctx context.Context, c *Client, p api.Pod, nonce string) string {
	ef := cpErrFile(nonce)
	var out cappedBuffer
	out.max = cpMaxErrOutput
	mw := newMarkerWriter(nonce, &out)
	script := "printf 'hubcp-%s-%s\\n' " + nonce + " err; cat " + ef + " 2>/dev/null; rm -f " + ef + "; exit 0\n"
	done := make(chan struct{})
	defer close(done)
	if runExec(ctx, c, p, &cpStdin{script: strings.NewReader(script), done: done}, mw, mw) != nil {
		return ""
	}
	return strings.TrimSpace(out.String())
}

// extractTar extracts entries under <base>/... into into/top. It refuses
// absolute names, .. segments, entries outside base, links that point
// outside, other entry types, and writing through a symlink.
func extractTar(r io.Reader, into, base, top string, list io.Writer) error {
	tr := tar.NewReader(r)
	type dirMode struct {
		path string
		mode fs.FileMode
	}
	var dirs []dirMode
	inside := func(name string) bool { return name == base || strings.HasPrefix(name, base+"/") }
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("reading the pod's tar stream: %w", err)
		}
		raw := hdr.Name
		if path.IsAbs(raw) || strings.HasPrefix(raw, `\`) || filepath.VolumeName(raw) != "" {
			return &cpUnsafeError{raw, "absolute path"}
		}
		if slices.Contains(strings.Split(strings.ReplaceAll(raw, `\`, "/"), "/"), "..") {
			return &cpUnsafeError{raw, "path has .."}
		}
		name := path.Clean(raw)
		if !inside(name) {
			return &cpUnsafeError{raw, "outside " + base}
		}
		rel := strings.TrimPrefix(name, base)
		target := filepath.Join(into, top+filepath.FromSlash(rel))
		if err := noSymlinkParents(into, top+filepath.FromSlash(rel)); err != nil {
			return &cpUnsafeError{raw, err.Error()}
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if fi, err := os.Lstat(target); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
				if err := os.Remove(target); err != nil {
					return err
				}
			}
			if err := os.MkdirAll(target, 0o700); err != nil {
				return err
			}
			dirs = append(dirs, dirMode{target, fs.FileMode(hdr.Mode).Perm()})
		case tar.TypeReg:
			if err := removeIfLink(target); err != nil {
				return err
			}
			f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
			if err != nil {
				return err
			}
			_, err = io.Copy(f, tr)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return err
			}
			if err := os.Chmod(target, fs.FileMode(hdr.Mode).Perm()); err != nil {
				return err
			}
		case tar.TypeSymlink:
			// Only relative targets without ..: a lexical check alone lets
			// chains like a -> . and b -> a/.. point outside on disk.
			ln := strings.ReplaceAll(hdr.Linkname, `\`, "/")
			if ln == "" || path.IsAbs(ln) || filepath.VolumeName(hdr.Linkname) != "" ||
				slices.Contains(strings.Split(ln, "/"), "..") || !inside(path.Join(path.Dir(name), ln)) {
				return &cpUnsafeError{raw, "symlink to " + hdr.Linkname + " may point outside " + base +
					" (only relative links without .. are copied)"}
			}
			if err := removeIfExists(target); err != nil {
				return err
			}
			if err := os.Symlink(filepath.FromSlash(hdr.Linkname), target); err != nil {
				return err
			}
		case tar.TypeLink:
			ln := path.Clean(hdr.Linkname)
			if path.IsAbs(hdr.Linkname) || !inside(ln) {
				return &cpUnsafeError{raw, "hard link to " + hdr.Linkname + " points outside " + base}
			}
			old := filepath.Join(into, top+filepath.FromSlash(strings.TrimPrefix(ln, base)))
			if err := noSymlinkParents(into, top+filepath.FromSlash(strings.TrimPrefix(ln, base))); err != nil {
				return &cpUnsafeError{raw, err.Error()}
			}
			// The source must be a regular file this copy already wrote.
			if fi, err := os.Lstat(old); err != nil || !fi.Mode().IsRegular() {
				return &cpUnsafeError{raw, "hard link to " + hdr.Linkname + " is not a regular file extracted before it"}
			}
			if err := removeIfExists(target); err != nil {
				return err
			}
			if err := os.Link(old, target); err != nil {
				return err
			}
		default:
			return &cpUnsafeError{raw, "not a file, directory or link"}
		}
		printf(list, "%s\n", target)
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := os.Chmod(dirs[i].path, dirs[i].mode); err != nil {
			return err
		}
	}
	return nil
}

// noSymlinkParents fails when a directory on the way from root to rel
// (rel's own last element excluded) is a symlink.
func noSymlinkParents(root, rel string) error {
	parts := strings.Split(filepath.Clean(rel), string(filepath.Separator))
	cur := root
	for _, part := range parts[:len(parts)-1] {
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("it goes through the symlink %s", cur)
		}
	}
	return nil
}

func removeIfLink(p string) error {
	if fi, err := os.Lstat(p); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		return os.Remove(p)
	}
	return nil
}

func removeIfExists(p string) error {
	if _, err := os.Lstat(p); err == nil {
		return os.Remove(p)
	}
	return nil
}
