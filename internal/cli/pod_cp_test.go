package cli

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-api/api"
)

// localShell runs the exec with the local sh, its tar, and extra PATH
// entries first (a fake tar).
func localShell(t *testing.T, pathFirst string) func(context.Context, io.Reader, io.Writer) int {
	t.Helper()
	tmp := t.TempDir() // the same for every exec, as in a pod
	return func(ctx context.Context, stdin io.Reader, out io.Writer) int {
		cmd := exec.CommandContext(ctx, "sh")
		cmd.Stdout, cmd.Stderr = out, out
		cmd.Env = append(os.Environ(), "COPYFILE_DISABLE=1", "TMPDIR="+tmp)
		if pathFirst != "" {
			cmd.Env = append(cmd.Env, "PATH="+pathFirst+string(os.PathListSeparator)+os.Getenv("PATH"))
		}
		in, err := cmd.StdinPipe()
		if err != nil {
			return 125
		}
		if err := cmd.Start(); err != nil {
			return 126
		}
		go func() {
			_, _ = io.Copy(in, stdin)
			_ = in.Close()
		}()
		var exit *exec.ExitError
		if err := cmd.Wait(); errors.As(err, &exit) {
			return exit.ExitCode()
		} else if err != nil {
			return 127
		}
		return 0
	}
}

func cpEnv(t *testing.T) (*fakeHub, *testEnv) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs sh and tar")
	}
	h, te := loggedInUser(t)
	seedPodCatalog(h)
	h.addPod("alpha", api.PodRunning)
	h.mu.Lock()
	h.execShell = localShell(t, "")
	h.mu.Unlock()
	return h, te
}

func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(body), 0o640))
	}
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	require.NoError(t, err)
	return string(b)
}

func TestPodCpUploadDownload(t *testing.T) {
	h, te := cpEnv(t)
	local, pod := t.TempDir(), t.TempDir()
	writeFiles(t, local, map[string]string{"f.txt": "one", "d/a.txt": "aaa", "d/sub/b.txt": "bbb"})
	require.NoError(t, os.Chmod(filepath.Join(local, "d", "a.txt"), 0o750))
	require.NoError(t, os.Symlink("sub/b.txt", filepath.Join(local, "d", "link")))

	// A file into a directory (trailing slash, created) and as a new name.
	res := te.run("", "pod", "cp", filepath.Join(local, "f.txt"), "alpha:"+pod+"/up/")
	require.Equal(t, 0, res.code, res.all())
	require.Empty(t, res.stdout, "quiet without -v")
	require.Equal(t, "one", readFile(t, filepath.Join(pod, "up", "f.txt")))
	res = te.run("", "pod", "cp", filepath.Join(local, "f.txt"), "alpha:"+pod+"/up/g.txt")
	require.Equal(t, 0, res.code, res.all())
	require.Equal(t, "one", readFile(t, filepath.Join(pod, "up", "g.txt")))

	// A directory into an existing directory, then as a new name, with -v.
	res = te.run("", "pod", "cp", filepath.Join(local, "d"), "alpha:"+pod+"/up")
	require.Equal(t, 0, res.code, res.all())
	require.Equal(t, "bbb", readFile(t, filepath.Join(pod, "up", "d", "sub", "b.txt")))
	res = te.run("", "pod", "cp", "-v", filepath.Join(local, "d"), "alpha:"+pod+"/copy")
	require.Equal(t, 0, res.code, res.all())
	require.Contains(t, res.stdout, filepath.Join(local, "d", "sub", "b.txt"))
	require.Equal(t, "aaa", readFile(t, filepath.Join(pod, "copy", "a.txt")))
	fi, err := os.Stat(filepath.Join(pod, "copy", "a.txt"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o750), fi.Mode().Perm(), "mode bits kept")
	link, err := os.Readlink(filepath.Join(pod, "copy", "link"))
	require.NoError(t, err)
	require.Equal(t, "sub/b.txt", link, "a symlink stays a symlink")

	// Download: a directory as a new name, then into an existing directory.
	back := t.TempDir()
	res = te.run("", "pod", "cp", "alpha:"+pod+"/copy", filepath.Join(back, "got"))
	require.Equal(t, 0, res.code, res.all())
	require.Equal(t, "bbb", readFile(t, filepath.Join(back, "got", "sub", "b.txt")))
	require.Equal(t, "bbb", readFile(t, filepath.Join(back, "got", "link")))
	fi, err = os.Stat(filepath.Join(back, "got", "a.txt"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o750), fi.Mode().Perm())
	res = te.run("", "pod", "cp", "-v", "alpha:"+pod+"/copy/", back)
	require.Equal(t, 0, res.code, res.all())
	require.Equal(t, "aaa", readFile(t, filepath.Join(back, "copy", "a.txt")))
	require.Contains(t, res.stdout, filepath.Join(back, "copy", "sub", "b.txt"))

	// A file: as a new name, and into a directory.
	res = te.run("", "pod", "cp", "alpha:"+pod+"/up/g.txt", filepath.Join(back, "h.txt"))
	require.Equal(t, 0, res.code, res.all())
	require.Equal(t, "one", readFile(t, filepath.Join(back, "h.txt")))
	res = te.run("", "pod", "cp", "alpha:"+pod+"/up/g.txt", back)
	require.Equal(t, 0, res.code, res.all())
	require.Equal(t, "one", readFile(t, filepath.Join(back, "g.txt")))
	require.Equal(t, "tty=false", h.execQuery)
}

func TestPodCpQuotedPath(t *testing.T) {
	_, te := cpEnv(t)
	local, pod := t.TempDir(), t.TempDir()
	writeFiles(t, local, map[string]string{"f.txt": "q"})
	odd := filepath.Join(pod, `it's "$HOME" ;x`)
	res := te.run("", "pod", "cp", filepath.Join(local, "f.txt"), "alpha:"+odd+"/")
	require.Equal(t, 0, res.code, res.all())
	require.Equal(t, "q", readFile(t, filepath.Join(odd, "f.txt")))
	back := t.TempDir()
	res = te.run("", "pod", "cp", "alpha:"+odd, filepath.Join(back, "x"))
	require.Equal(t, 0, res.code, res.all())
	require.Equal(t, "q", readFile(t, filepath.Join(back, "x", "f.txt")))
	require.Contains(t, cpUploadScript("n", "/a/it's", 1024, 1024), `'/a/it'\''s'`)
}

func TestPodCpErrors(t *testing.T) {
	h, te := cpEnv(t)
	local, pod := t.TempDir(), t.TempDir()
	writeFiles(t, local, map[string]string{"f.txt": "x"})
	writeFiles(t, pod, map[string]string{"r.txt": "r"})

	for _, args := range [][]string{{"a", "b"}, {"alpha:/x", "alpha:/y"}} {
		res := te.run("", append([]string{"pod", "cp"}, args...)...)
		require.NotEqual(t, 0, res.code)
		require.Contains(t, res.stderr, "exactly one side")
	}
	res := te.run("", "pod", "cp", "alpha:", local)
	require.Contains(t, res.stderr, "give a path in the pod")

	res = te.run("", "pod", "cp", "alpha:"+pod+"/missing", local)
	require.NotEqual(t, 0, res.code)
	require.Contains(t, res.stderr, "no such file or directory: "+pod+"/missing")

	h.addPod("asleep", api.PodStopped)
	res = te.run("", "pod", "cp", filepath.Join(local, "f.txt"), "asleep:/x/")
	require.NotEqual(t, 0, res.code)
	require.Contains(t, res.stderr, "not Running")

	// No tar in the pod.
	h.mu.Lock()
	h.execShell = func(context.Context, io.Reader, io.Writer) int { return cpNoTarExit }
	h.mu.Unlock()
	res = te.run("", "pod", "cp", filepath.Join(local, "f.txt"), "alpha:/x/")
	require.NotEqual(t, 0, res.code)
	require.Contains(t, res.stderr, "no tar in pod alpha")

	// The pod's tar fails: its stderr is shown, both ways.
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "tar"), []byte("#!/bin/sh\necho 'tar: boom' >&2\nexit 2\n"), 0o755))
	h.mu.Lock()
	h.execShell = localShell(t, bin)
	h.mu.Unlock()
	res = te.run("", "pod", "cp", "alpha:"+pod+"/r.txt", local)
	require.NotEqual(t, 0, res.code)
	require.Contains(t, res.stderr, "tar: boom")
	require.Contains(t, res.stderr, "copy from pod alpha failed (exit status 2)")
	res = te.run("", "pod", "cp", filepath.Join(local, "f.txt"), "alpha:"+pod+"/")
	require.NotEqual(t, 0, res.code)
	require.Contains(t, res.stderr, "tar: boom")
	require.Contains(t, res.stderr, "copy to pod alpha failed (exit status 2)")
}

func TestParseCpArg(t *testing.T) {
	require.Equal(t, cpArg{pod: "p", path: "/x", remote: true}, parseCpArg("p:/x"))
	require.Equal(t, cpArg{path: "./a:b"}, parseCpArg("./a:b"))
	require.Equal(t, cpArg{path: ":x"}, parseCpArg(":x"))
	require.Equal(t, cpArg{path: "plain"}, parseCpArg("plain"))
}

type tarEntry struct {
	name, link string
	typ        byte
}

func tarOf(t *testing.T, entries ...tarEntry) io.Reader {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for _, e := range entries {
		hdr := &tar.Header{Name: e.name, Linkname: e.link, Typeflag: e.typ, Mode: 0o644}
		if e.typ == tar.TypeDir {
			hdr.Mode = 0o755
		}
		if e.typ == tar.TypeReg {
			hdr.Size = 1
		}
		require.NoError(t, tw.WriteHeader(hdr))
		if e.typ == tar.TypeReg {
			_, err := tw.Write([]byte("x"))
			require.NoError(t, err)
		}
	}
	require.NoError(t, tw.Close())
	return &b
}

func TestExtractTarRejectsUnsafe(t *testing.T) {
	const dir = tar.TypeDir
	cases := []struct {
		entries []tarEntry
		bad     string
	}{
		{[]tarEntry{{"d/", "", dir}, {"d/../x", "", tar.TypeReg}}, "d/../x"},
		{[]tarEntry{{"../x", "", tar.TypeReg}}, "../x"},
		{[]tarEntry{{"/etc/x", "", tar.TypeReg}}, "/etc/x"},
		{[]tarEntry{{"other/x", "", tar.TypeReg}}, "other/x"},
		{[]tarEntry{{"d/", "", dir}, {"d/l", "../../x", tar.TypeSymlink}}, "d/l"},
		{[]tarEntry{{"d/", "", dir}, {"d/l", "/etc", tar.TypeSymlink}}, "d/l"},
		{[]tarEntry{{"d/", "", dir}, {"d/h", "/etc/passwd", tar.TypeLink}}, "d/h"},
		{[]tarEntry{{"d/", "", dir}, {"d/fifo", "", tar.TypeFifo}}, "d/fifo"},
		// A chain that is inside lexically but not on disk: a is d itself,
		// so a/.. is d's parent.
		{[]tarEntry{{"d/", "", dir}, {"d/a", ".", tar.TypeSymlink}, {"d/b", "a/..", tar.TypeSymlink},
			{"d/c", "b/..", tar.TypeSymlink}, {"d/k", "c/.ssh/authorized_keys", tar.TypeSymlink}}, "d/b"},
		{[]tarEntry{{"d/", "", dir}, {"d/x", "sub/../../y", tar.TypeSymlink}}, "d/x"},
		{[]tarEntry{{"d/", "", dir}, {"d/w", `..\x`, tar.TypeSymlink}}, "d/w"},
		{[]tarEntry{{"d/", "", dir}, {"d/f", "", tar.TypeReg}, {"d/l", "f", tar.TypeSymlink}, {"d/h", "d/l", tar.TypeLink}}, "d/h"},
		{[]tarEntry{{"d/", "", dir}, {"d/sub/", "", dir}, {"d/h", "d/sub", tar.TypeLink}}, "d/h"},
		{[]tarEntry{{"d/", "", dir}, {"d/h", "d/later", tar.TypeLink}}, "d/h"},
		{[]tarEntry{{"d/", "", dir}, {"d/dev", "", tar.TypeChar}}, "d/dev"},
	}
	for _, tc := range cases {
		into := t.TempDir()
		err := extractTar(tarOf(t, tc.entries...), into, "d", "out", io.Discard)
		var unsafe *cpUnsafeError
		require.ErrorAs(t, err, &unsafe, tc.bad)
		require.Equal(t, tc.bad, unsafe.entry)
		require.Contains(t, err.Error(), tc.bad)
	}

	// A symlink inside is fine, but a later entry may not go through one
	// (even an inside one whose target was swapped on disk).
	into := t.TempDir()
	outside := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(into, "out"), 0o755))
	require.NoError(t, os.Symlink(outside, filepath.Join(into, "out", "s")))
	err := extractTar(tarOf(t, tarEntry{"d/", "", dir}, tarEntry{"d/s/x", "", tar.TypeReg}), into, "d", "out", io.Discard)
	var unsafe *cpUnsafeError
	require.ErrorAs(t, err, &unsafe)
	require.Contains(t, err.Error(), "goes through the symlink")
	entries, _ := os.ReadDir(outside)
	require.Empty(t, entries, "nothing written outside")

	into = t.TempDir()
	require.NoError(t, extractTar(tarOf(t, tarEntry{"d/", "", dir}, tarEntry{"d/f", "", tar.TypeReg},
		tarEntry{"d/l", "f", tar.TypeSymlink}, tarEntry{"d/h", "d/f", tar.TypeLink},
		tarEntry{"d/sub/", "", dir}, tarEntry{"d/sub/file", "", tar.TypeReg}, tarEntry{"d/x", "sub/file", tar.TypeSymlink}),
		into, "d", "out", io.Discard))
	require.Equal(t, "x", readFile(t, filepath.Join(into, "out", "l")))
	require.Equal(t, "x", readFile(t, filepath.Join(into, "out", "x")), "x -> sub/file works")
	require.Equal(t, "x", readFile(t, filepath.Join(into, "out", "h")))
}
