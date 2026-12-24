package engine

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
)

// fakeProc is a /proc that says what the rule reads.
func fakeProc(t *testing.T, protected, status, uidMap string) string {
	t.Helper()
	d := t.TempDir()
	for name, text := range map[string]string{"sys/fs/protected_hardlinks": protected, "self/status": status, "self/uid_map": uidMap} {
		p := filepath.Join(d, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if text == "" {
			continue
		}
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

const (
	noCaps  = "Name:\tholdfast\nCapPrm:\tffffffffffffffff\nCapEff:\t0000000000000000\nCapBnd:\tffffffffffffffff\n"
	fowner  = "Name:\tholdfast\nCapEff:\t0000000000000008\nCapBnd:\t0000000000000000\n"
	allUIDs = "         0          0 4294967295\n"
)

func somebodyElse() int { return os.Geteuid() + 1 }

// giveToRoot makes path a file of root's, which takes sudo. Only a CI runner is asked for it.
func giveToRoot(t *testing.T, path string) {
	t.Helper()
	if os.Getenv("CI") == "" || os.Geteuid() == 0 {
		t.Skip("needs a runner that is not root and may use sudo")
	}
	if out, err := exec.Command("sudo", "-n", "chown", "0:0", path).CombinedOutput(); err != nil {
		t.Fatalf("chown: %v %s", err, out)
	}
}

func TestLinkRule_WhoMayLinkAFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may write to any file")
	}
	file := filepath.Join(t.TempDir(), "film.mkv")
	for _, tc := range []struct {
		name                      string
		protected, status, uidMap string
		mode                      os.FileMode
		uid                       func() int
		refused                   bool
	}{
		{"another's, read only", "1\n", noCaps, allUIDs, 0o444, somebodyElse, true},
		{"another's, writable", "1\n", noCaps, allUIDs, 0o644, somebodyElse, false},
		{"one's own, read only", "1\n", noCaps, allUIDs, 0o444, os.Geteuid, false},
		{"the rule is off", "0\n", noCaps, allUIDs, 0o444, somebodyElse, false},
		{"the host does not say", "", noCaps, allUIDs, 0o444, somebodyElse, false},
		{"the capability", "1\n", fowner, allUIDs, 0o444, somebodyElse, false},
		{"the capability, and an owner without a number here", "1\n", fowner, "4294967290 0 1\n", 0o444, somebodyElse, true},
		{"capabilities unknown", "1\n", "", allUIDs, 0o444, somebodyElse, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_ = os.Remove(file)
			if err := os.WriteFile(file, nil, tc.mode); err != nil {
				t.Fatal(err)
			}
			rule := linkRule{proc: fakeProc(t, tc.protected, tc.status, tc.uidMap), uid: tc.uid}
			if err := rule.refuses(file); (err != nil) != tc.refused {
				t.Errorf("refused = %v, want %v", err, tc.refused)
			}
		})
	}
	if err := (linkRule{}).refuses(filepath.Join(filepath.Dir(file), "gone.mkv")); err != nil {
		t.Errorf("a file that is not there: %v", err)
	}
}

// The rule says what the kernel does.
func TestLinkRule_AgreesWithTheKernel(t *testing.T) {
	for _, tc := range []struct {
		name  string
		mode  os.FileMode
		roots bool
	}{{"own", 0o444, false}, {"root's, read only", 0o644, true}, {"root's, writable", 0o666, true}} {
		t.Run(tc.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "film.mkv")
			if err := errors.Join(os.WriteFile(file, nil, 0o600), os.Chmod(file, tc.mode)); err != nil {
				t.Fatal(err)
			}
			if tc.roots {
				giveToRoot(t, file)
			}
			said, did := linkRule{}.refuses(file), os.Link(file, file+".link")
			if (said != nil) != errors.Is(did, syscall.EPERM) {
				t.Errorf("the rule says %v, and the kernel %v", said, did)
			}
		})
	}
}

func TestLinkRule_WhoMayReplaceAFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may write to any folder")
	}
	const dacOverride = "CapEff:\t0000000000000002\n"
	const sticky = 0o777 | os.ModeSticky
	for _, tc := range []struct {
		name           string
		folder         os.FileMode
		status, uidMap string
		uid            func() int
		refused        string // in what the refusal says, "" for none
	}{
		{"a folder one may write to", 0o755, noCaps, allUIDs, os.Geteuid, ""},
		{"a folder one may not", 0o555, noCaps, allUIDs, os.Geteuid, "permission denied"},
		{"and the capability to write anywhere", 0o555, dacOverride, allUIDs, os.Geteuid, ""},
		{"the capability, and an owner without a number here", 0o555, dacOverride, "4294967290 0 1\n", os.Geteuid, "permission denied"},
		{"another capability", 0o555, fowner, allUIDs, os.Geteuid, "permission denied"},
		{"capabilities unknown", 0o555, "", allUIDs, os.Geteuid, ""},
		{"a sticky folder, one's own film", sticky, noCaps, allUIDs, os.Geteuid, ""},
		{"a sticky folder, another's film", sticky, noCaps, allUIDs, somebodyElse, "sticky"},
		{"a sticky folder, another's film, and the capability", sticky, fowner, allUIDs, somebodyElse, ""},
		{"another's film, and no sticky bit", 0o777, noCaps, allUIDs, somebodyElse, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "lib")
			film := filepath.Join(dir, "film.mkv")
			if err := errors.Join(os.Mkdir(dir, 0o755), os.WriteFile(film, nil, 0o600), os.Chmod(dir, tc.folder)); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
			rule := linkRule{proc: fakeProc(t, "1\n", tc.status, tc.uidMap), uid: tc.uid}
			err := rule.refusesReplacing(film)
			if (err != nil) != (tc.refused != "") || err != nil && !strings.Contains(err.Error(), tc.refused) {
				t.Errorf("refused = %v, want %q", err, tc.refused)
			}
		})
	}
	if err := (linkRule{}).refusesReplacing(filepath.Join(t.TempDir(), "gone", "film.mkv")); err != nil {
		t.Errorf("a folder that is not there: %v", err)
	}
}

// The rule says what the kernel does, for a folder and a film that are root's or one's own.
func TestLinkRule_AgreesWithTheKernelAboutReplacing(t *testing.T) {
	const sticky = 0o777 | os.ModeSticky
	for _, tc := range []struct {
		name             string
		folder           os.FileMode
		rootsDir, rootsF bool
	}{
		{"own folder", 0o755, false, false},
		{"own folder, read only", 0o555, false, false},
		{"root's folder", 0o755, true, false},
		{"root's open folder, root's film", 0o777, true, true},
		{"own sticky folder, root's film", sticky, false, true},
		{"root's sticky folder, own film", sticky, true, false},
		{"root's sticky folder, root's film", sticky, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "lib")
			film, replacement := filepath.Join(dir, "film.mkv"), filepath.Join(dir, "new.mkv")
			if err := errors.Join(os.Mkdir(dir, 0o755), os.WriteFile(film, nil, 0o644), os.WriteFile(replacement, nil, 0o644),
				os.Chmod(dir, tc.folder)); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if tc.rootsDir || tc.rootsF {
					_ = exec.Command("sudo", "-n", "chown", "-R", strconv.Itoa(os.Geteuid()), dir).Run()
				}
				_ = os.Chmod(dir, 0o755)
			})
			if tc.rootsF {
				giveToRoot(t, film)
			}
			if tc.rootsDir {
				giveToRoot(t, dir)
			}
			said, did := linkRule{}.refusesReplacing(film), os.Rename(replacement, film)
			if (said != nil) != errors.Is(did, os.ErrPermission) {
				t.Errorf("the rule says %v, and the kernel %v", said, did)
			}
		})
	}
}

// A film of another user that holdfast cannot write to is not encoded on every scan for a swap
// that cannot happen.
func TestLinkRule_AFilmThatCannotBeLinkedCostsNoEncode(t *testing.T) {
	for _, real := range []bool{true, false} {
		name := "by the test's rule"
		if real {
			name = "by the kernel's rule"
		}
		t.Run(name, func(t *testing.T) {
			if os.Geteuid() == 0 {
				t.Skip("root may link any file")
			}
			r := newUndoRig(t, nil, "tv")
			films := []string{r.rec.source(t, filepath.Join(r.root, "tv", "one.mkv")), r.rec.source(t, filepath.Join(r.root, "tv", "two.mkv"))}
			for _, f := range films {
				if err := os.Chmod(f, 0o444); err != nil {
					t.Fatal(err)
				}
				if real {
					giveToRoot(t, f)
				}
			}
			if !real {
				r.eng.linkRule = linkRule{proc: fakeProc(t, "1\n", noCaps, allUIDs), uid: somebodyElse}
			}
			for range 2 {
				for _, f := range films {
					r.process(t, f)
					if row, ok := ledgerRowFor(t, r.ts, f); encoded(r.rec, f) || !ok || row.Status != store.Skipped || row.Outcome.Reason != SkipUndoRetentionFailed {
						t.Fatalf("encoded = %v, row = %s %q (found %v)", encoded(r.rec, f), row.Status, row.Outcome.Reason, ok)
					}
				}
			}
			warned := 0
			for _, line := range jsonRecords(t, r.logs.String()) {
				if next, _ := line["next"].(string); line["level"] == "WARN" && strings.Contains(next, "write access") {
					warned++
					if owner, _ := line["owner"].(string); !strings.Contains(owner, "uid ") {
						t.Errorf("the warning does not name the owner: %v", line)
					}
				}
			}
			if warned != 1 {
				t.Errorf("warned %d times, want once for one owner", warned)
			}
			if pf := r.eng.planFile(context.Background(), films[0], r.ts, r.eng.Probe.VideoProps, new(int)); pf.Guard != SkipUndoRetentionFailed {
				t.Errorf("the plan reports %+v", pf)
			}
			// An interrupted run's link is there already, so none has to be made.
			link := retainedPathFor(films[1], probe.Fingerprint(films[1]))
			if !real {
				if err := errors.Join(os.MkdirAll(filepath.Dir(link), 0o755), os.Link(films[1], link)); err != nil {
					t.Fatal(err)
				}
				if err := r.eng.undo().cannotRetain(context.Background(), films[1], probe.Fingerprint(films[1])); err != nil {
					t.Errorf("a link that is already there is refused: %v", err)
				}
			}
			allow := exec.Command("chmod", "0666", films[0])
			if real {
				allow = exec.Command("sudo", "-n", "chmod", "0666", films[0])
			}
			if out, err := allow.CombinedOutput(); err != nil {
				t.Fatalf("chmod: %v %s", err, out)
			}
			r.process(t, films[0])
			if codecOf(t, r.ffprobe, films[0]) != "hevc" {
				t.Error("the film is still not swapped with write access to it")
			}
		})
	}
}

// A run killed during the link test leaves both its files, and a sweep removes them.
func TestLinkTest_ASweepRemovesWhatAKilledRunLeft(t *testing.T) {
	r := newUndoRig(t, nil, "tv")
	src := r.rec.source(t, filepath.Join(r.root, "tv", "film.mkv"))
	var left []string
	r.eng.lookAtLink = func(p string) (os.FileInfo, error) {
		// The names the test uses, under another file so that the test's own tidying misses them.
		kept := filepath.Join(filepath.Dir(p), "left-"+filepath.Base(p))
		left = append(left, kept)
		return nil, errors.Join(os.Link(p, kept), errors.New("no answer"))
	}
	r.process(t, src)
	if len(left) != 2 || !exists(left[0]) || !exists(left[1]) {
		t.Fatalf("the fixture left %v", left)
	}
	r.restart(t, nil)
	r.eng.cleanStaleTemps(context.Background())
	for _, p := range left {
		if exists(p) {
			t.Errorf("the sweep kept %s", p)
		}
	}
	if s := r.logs.String(); strings.Contains(s, "only copy") || strings.Contains(s, "NO RECORD") {
		t.Errorf("a test file was taken for a film:\n%s", s)
	}
}

// A name that could not be looked at is no answer about the file system.
func TestLinkTest_AFailedLookIsNoAnswer(t *testing.T) {
	r := newUndoRig(t, nil, "tv")
	for i, end := range []string{".tmp", ".link"} {
		src := r.rec.source(t, filepath.Join(r.root, "tv", []string{"one.mkv", "two.mkv"}[i]))
		r.eng.lookAtLink = func(p string) (os.FileInfo, error) {
			if strings.HasSuffix(p, end) {
				return nil, syscall.EIO
			}
			return os.Lstat(p)
		}
		r.process(t, src)
		if codecOf(t, r.ffprobe, src) != "hevc" {
			t.Errorf("a look at %s that failed once kept the film out", end)
		}
	}
	if n := strings.Count(r.logs.String(), "serverino"); n != 0 {
		t.Errorf("%d warning(s) about a file system nobody has an answer for", n)
	}
}
