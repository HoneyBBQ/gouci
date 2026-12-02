package gouci

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

var errTestAbort = errors.New("abort test transaction")

func newTestStore(t *testing.T, opts ...Option) (*Store, string, string, string) {
	t.Helper()
	root := t.TempDir()
	confDir := filepath.Join(root, "config")
	conf2Dir := filepath.Join(root, "conf2")
	deltaDir := filepath.Join(root, "delta")
	for _, dir := range []string{confDir, conf2Dir, deltaDir} {
		err := os.MkdirAll(dir, 0o700)
		if err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	allOpts := make([]Option, 0, 3+len(opts))
	allOpts = append(allOpts, WithConfDir(confDir), WithConf2Dir(conf2Dir), WithDeltaDir(deltaDir))
	allOpts = append(allOpts, opts...)

	return NewStore(allOpts...), confDir, conf2Dir, deltaDir
}

func TestStorePackagesFiltering(t *testing.T) {
	store, confDir, _, _ := newTestStore(t)

	writeFile(t, filepath.Join(confDir, "network"), "config interface 'lan'\n", 0o600)
	writeFile(t, filepath.Join(confDir, "ddns-scripts"), "config service 'a'\n", 0o600)
	writeFile(t, filepath.Join(confDir, ".hidden"), "config x\n", 0o600)
	writeFile(t, filepath.Join(confDir, "network.bak"), "config x\n", 0o600)
	mustNilErr(t, os.MkdirAll(filepath.Join(confDir, "subdir"), 0o700))

	realTarget := filepath.Join(t.TempDir(), "real_wireless")
	writeFile(t, realTarget, "config wifi-device 'radio0'\n", 0o600)
	mustNilErr(t, os.Symlink(realTarget, filepath.Join(confDir, "wireless")))

	pkgs, err := store.Packages()
	mustNilErr(t, err)
	want := []string{"ddns-scripts", "network", "wireless"}
	if !slices.Equal(pkgs, want) {
		t.Fatalf("Packages() = %v, want %v", pkgs, want)
	}
}

func TestStoreUpdateNoOpPreservesMtimeAndInode(t *testing.T) {
	store, confDir, _, _ := newTestStore(t)
	target := filepath.Join(confDir, "network")
	initial := "# hand-written comment\nconfig interface \"lan\"\n\toption proto \"static\"\n"
	writeFile(t, target, initial, 0o640)

	oldTime := time.Now().Add(-10 * time.Minute)
	mustNilErr(t, os.Chtimes(target, oldTime, oldTime))
	beforeStat, err := os.Stat(target)
	mustNilErr(t, err)

	res, err := store.Update(context.Background(), "network", func(pkg *Package) error {
		lan, _ := pkg.Section("lan")

		return lan.Set("proto", "static")
	})
	mustNilErr(t, err)
	if res.Changed || len(res.Changes) != 0 {
		t.Fatalf("expected Changed=false, got %+v", res)
	}
	assertSameMtimeAndInode(t, target, beforeStat)
}

func TestStoreUpdatePreservesModeAndCleansTempFiles(t *testing.T) {
	store, confDir, _, _ := newTestStore(t)
	target := filepath.Join(confDir, "network")
	writeFile(t, target, "config interface 'lan'\n\toption proto 'static'\n", 0o640)

	res, err := store.Update(context.Background(), "network", func(pkg *Package) error {
		lan, _ := pkg.Section("lan")

		return lan.Set("proto", "dhcp")
	})
	mustNilErr(t, err)
	if !res.Changed || len(res.Changes) != 1 {
		t.Fatalf("expected 1 change, got %+v", res)
	}
	st, err := os.Stat(target)
	mustNilErr(t, err)
	if st.Mode().Perm() != 0o640 {
		t.Errorf("mode = %o, want 0640 preserved", st.Mode().Perm())
	}
	entries, err := os.ReadDir(confDir)
	mustNilErr(t, err)
	if len(entries) != 1 {
		t.Errorf("unexpected leftover files in confDir: %d", len(entries))
	}
}

func TestStoreNewPackageNoOrphanOnErrorOrNoOp(t *testing.T) {
	store, confDir, _, _ := newTestStore(t, WithFileMode(0o600))
	target := filepath.Join(confDir, "fresh")

	_, err := store.Update(context.Background(), "fresh", func(pkg *Package) error {
		_, _ = pkg.AddSection("system", "main")

		return errTestAbort
	})
	assertErrIs(t, err, errTestAbort)
	assertNotExists(t, target)

	res, err := store.Update(context.Background(), "fresh", func(*Package) error { return nil })
	mustNilErr(t, err)
	if res.Changed {
		t.Fatalf("expected Changed=false, got %+v", res)
	}
	assertNotExists(t, target)

	res, err = store.Update(context.Background(), "fresh", func(pkg *Package) error {
		s, addErr := pkg.AddSection("system", "main")
		if addErr != nil {
			return addErr
		}

		return s.Set("hostname", "router")
	})
	mustNilErr(t, err)
	if !res.Changed {
		t.Fatal("expected Changed=true when creating package")
	}
	st, err := os.Stat(target)
	mustNilErr(t, err)
	if st.Mode().Perm() != 0o600 {
		t.Errorf("new file mode = %o, want 0600", st.Mode().Perm())
	}
}

func TestStoreConf2DirAndSymlink(t *testing.T) {
	store, confDir, conf2Dir, _ := newTestStore(t)
	writeFile(t, filepath.Join(confDir, "system"), "config system\n\toption hostname 'flash'\n", 0o600)
	writeFile(t, filepath.Join(conf2Dir, "system"), "config system\n\toption hostname 'runtime'\n", 0o600)

	pkg, err := store.Load("system")
	mustNilErr(t, err)
	sys, _ := pkg.Section("@system[0]")
	assertScalar(t, sys, "hostname", "runtime")

	_, err = store.Update(context.Background(), "system", func(p *Package) error {
		s, _ := p.Section("@system[0]")

		return s.Set("hostname", "runtime2")
	})
	mustNilErr(t, err)

	flashRaw, _ := os.ReadFile(filepath.Join(confDir, "system"))
	if !bytes.Contains(flashRaw, []byte("'flash'")) {
		t.Errorf("ConfDir file should be untouched, got:\n%s", flashRaw)
	}
	runtimeRaw, _ := os.ReadFile(filepath.Join(conf2Dir, "system"))
	if !bytes.Contains(runtimeRaw, []byte("'runtime2'")) {
		t.Errorf("Conf2Dir file not updated, got:\n%s", runtimeRaw)
	}

	realPath := filepath.Join(t.TempDir(), "real_dhcp")
	writeFile(t, realPath, "config dnsmasq\n\toption domain 'lan'\n", 0o600)
	linkPath := filepath.Join(confDir, "dhcp")
	mustNilErr(t, os.Symlink(realPath, linkPath))

	_, err = store.Update(context.Background(), "dhcp", func(p *Package) error {
		s, _ := p.Section("@dnsmasq[0]")

		return s.Set("domain", "home.arpa")
	})
	mustNilErr(t, err)
	linfo, err := os.Lstat(linkPath)
	mustNilErr(t, err)
	if linfo.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected %s to remain a symlink", linkPath)
	}
	gotReal, _ := os.ReadFile(realPath)
	if !bytes.Contains(gotReal, []byte("'home.arpa'")) {
		t.Errorf("symlink target not updated: %s", gotReal)
	}
}

func TestStoreDeltaRejectAndMerge(t *testing.T) {
	storeMerge, confDir, _, deltaDir := newTestStore(t, WithDeltaPolicy(DeltaMerge))
	storeReject := NewStore(
		WithConfDir(confDir),
		WithConf2Dir(""),
		WithDeltaDir(deltaDir),
		WithDeltaPolicy(DeltaReject),
	)

	writeFile(t, filepath.Join(confDir, "network"), "config interface 'lan'\n\toption ipaddr '192.168.1.1'\n", 0o600)
	writeFile(t, filepath.Join(deltaDir, "network"), "", 0o600)

	_, err := storeReject.Load("network")
	mustNilErr(t, err)

	writeFile(t, filepath.Join(deltaDir, "network"), "network.lan.ipaddr='10.10.0.1'\n", 0o600)
	_, err = storeReject.Load("network")
	assertErrIs(t, err, ErrDirtyDelta)
	_, err = storeReject.Update(context.Background(), "network", func(*Package) error { return nil })
	assertErrIs(t, err, ErrDirtyDelta)

	loaded, err := storeMerge.Load("network")
	mustNilErr(t, err)
	lan, _ := loaded.Section("lan")
	assertScalar(t, lan, "ipaddr", "10.10.0.1")

	res, err := storeMerge.Update(context.Background(), "network", func(p *Package) error {
		s, _ := p.Section("lan")

		return s.Set("netmask", "255.255.255.0")
	})
	mustNilErr(t, err)
	if !res.Changed {
		t.Fatal("expected Changed=true")
	}
	assertDeltaTruncated(t, filepath.Join(deltaDir, "network"))
}

func TestStoreDeltaNetNoOpSkipsConfigWrite(t *testing.T) {
	storeMerge, confDir, _, deltaDir := newTestStore(t, WithDeltaPolicy(DeltaMerge))
	confPath := filepath.Join(confDir, "network")
	deltaPath := filepath.Join(deltaDir, "network")
	writeFile(t, confPath, "config interface 'lan'\n\toption ipaddr '10.10.0.1'\n", 0o600)
	writeFile(t, deltaPath, "network.lan.ipaddr='10.10.0.1'\n", 0o600)

	beforeStat, err := os.Stat(confPath)
	mustNilErr(t, err)

	res, err := storeMerge.Update(context.Background(), "network", func(*Package) error { return nil })
	mustNilErr(t, err)
	if res.Changed {
		t.Fatalf("expected Changed=false, got %+v", res)
	}
	afterStat, err := os.Stat(confPath)
	mustNilErr(t, err)
	if !os.SameFile(beforeStat, afterStat) {
		t.Error("net no-op delta should not rewrite config file")
	}
	assertDeltaTruncated(t, deltaPath)
}

func TestStoreExportRestoreAndReadOnly(t *testing.T) {
	store, confDir, _, deltaDir := newTestStore(t)
	orig := "# keep comment\nconfig interface 'lan'\n\toption ipaddr '192.168.1.1'\n"
	writeFile(t, filepath.Join(confDir, "network"), orig, 0o600)

	snap, err := store.ExportRaw("network")
	mustNilErr(t, err)
	if string(snap) != orig {
		t.Fatalf("ExportRaw mismatch: %q", snap)
	}

	_, err = store.Update(context.Background(), "network", func(p *Package) error {
		s, _ := p.Section("lan")

		return s.Set("ipaddr", "10.99.0.1")
	})
	mustNilErr(t, err)

	writeFile(t, filepath.Join(deltaDir, "network"), "network.lan.ipaddr='10.88.0.1'\n", 0o600)
	mustNilErr(t, store.RestoreRaw(context.Background(), "network", snap))
	got, _ := os.ReadFile(filepath.Join(confDir, "network"))
	if string(got) != orig {
		t.Fatalf("restored content mismatch: %q", got)
	}
	assertDeltaTruncated(t, filepath.Join(deltaDir, "network"))

	err = store.RestoreRaw(context.Background(), "network", []byte("invalid syntax\n"))
	assertErrIs(t, err, ErrInvalidSyntax)
	assertReadOnlyAndMissingErrors(t, confDir, snap)
}

func assertReadOnlyAndMissingErrors(t *testing.T, confDir string, snap []byte) {
	t.Helper()
	roStore := NewStore(WithConfDir(confDir), WithReadOnly(true))
	_, err := roStore.Update(context.Background(), "network", func(*Package) error { return nil })
	assertErrIs(t, err, ErrReadOnly)
	assertErrIs(t, roStore.RestoreRaw(context.Background(), "network", snap), ErrReadOnly)
	_, err = roStore.Load("missing")
	assertErrIs(t, err, ErrNotFound)
	_, err = roStore.ExportRaw("missing")
	assertErrIs(t, err, ErrNotFound)
	_, err = roStore.Load("../bad")
	assertErrIs(t, err, ErrInvalidName)
}

func TestStoreConcurrentUpdatesZeroLostUpdates(t *testing.T) {
	store, confDir, _, _ := newTestStore(t)
	writeFile(t, filepath.Join(confDir, "batch"), "config bag 'items'\n", 0o600)

	const workers = 16
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			_, err := store.Update(context.Background(), "batch", func(p *Package) error {
				bag, ok := p.Section("items")
				if !ok {
					return ErrNotFound
				}

				return bag.AddList("entry", fmt.Sprintf("item-%02d", id))
			})
			if err != nil {
				errCh <- err
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent Update failed: %v", err)
	}

	pkg, err := store.Load("batch")
	mustNilErr(t, err)
	bag, _ := pkg.Section("items")
	items, ok := bag.GetList("entry")
	if !ok || len(items) != workers {
		t.Fatalf("got %d items (%v), want %d", len(items), items, workers)
	}
}

func TestStoreFlockContextCancellation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("flock test requires unix")
	}
	store, confDir, _, _ := newTestStore(t)
	target := filepath.Join(confDir, "locked")
	writeFile(t, target, "config item 'a'\n\toption v '1'\n", 0o600)

	holder, err := os.OpenFile(target, os.O_RDWR, 0)
	mustNilErr(t, err)
	err = flockFile(context.Background(), holder, true)
	if err != nil {
		_ = holder.Close()
		t.Fatal(err)
	}
	defer unlockAndClose(holder)

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	_, err = store.Update(ctx, "locked", func(p *Package) error {
		s, _ := p.Section("a")

		return s.Set("v", "2")
	})
	assertErrIs(t, err, context.DeadlineExceeded)
}

func TestStoreInodeReplacementRetry(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("flock inode-replacement test requires unix")
	}
	store, confDir, _, _ := newTestStore(t)
	target := filepath.Join(confDir, "race")
	writeFile(t, target, "config item 'a'\n\toption v 'old'\n", 0o600)

	// External writer locks the old inode before atomically replacing target.
	holder, err := os.OpenFile(target, os.O_RDWR, 0)
	mustNilErr(t, err)
	mustNilErr(t, flockFile(context.Background(), holder, true))

	done := make(chan error, 1)
	go func() {
		_, updErr := store.Update(context.Background(), "race", func(p *Package) error {
			s, ok := p.Section("a")
			if !ok {
				return ErrNotFound
			}

			return s.Set("from_go", "yes")
		})
		done <- updErr
	}()

	// Give the goroutine time to block on the old inode's flock, then atomically replace target.
	time.Sleep(20 * time.Millisecond)
	replacement := filepath.Join(confDir, ".race.external")
	writeFile(t, replacement, "config item 'a'\n\toption v 'from_external'\n", 0o600)
	mustNilErr(t, os.Rename(replacement, target))
	unlockAndClose(holder)

	mustNilErr(t, <-done)
	pkg, err := store.Load("race")
	mustNilErr(t, err)
	sec, _ := pkg.Section("a")
	assertScalar(t, sec, "v", "from_external")
	assertScalar(t, sec, "from_go", "yes")
}

func TestStoreConcurrentNewPackageCreation(t *testing.T) {
	store, confDir, _, _ := newTestStore(t)
	const workers = 8
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			_, err := store.Update(context.Background(), "brandnew", func(p *Package) error {
				bag, ok := p.Section("items")
				if !ok {
					var addErr error
					bag, addErr = p.AddSection("bag", "items")
					if addErr != nil {
						return addErr
					}
				}

				return bag.AddList("entry", fmt.Sprintf("w-%02d", id))
			})
			if err != nil {
				errCh <- err
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent new-package Update failed: %v", err)
	}

	pkg, err := store.Load("brandnew")
	mustNilErr(t, err)
	bag, _ := pkg.Section("items")
	items, ok := bag.GetList("entry")
	if !ok || len(items) != workers {
		t.Fatalf("got %d items (%v), want %d", len(items), items, workers)
	}
	_, statErr := os.Stat(filepath.Join(confDir, "brandnew"))
	mustNilErr(t, statErr)
}

func TestStoreWithLoggerAndCorruptFiles(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	store, confDir, _, deltaDir := newTestStore(t, WithLogger(logger))

	writeFile(t, filepath.Join(confDir, "net"), "config interface 'lan'\n", 0o600)
	writeFile(t, filepath.Join(deltaDir, "net"), "net.bad line\n", 0o600)
	_, err := store.Load("net")
	mustNilErr(t, err)
	if logBuf.Len() == 0 {
		t.Error("expected WithLogger to record warning for malformed delta line")
	}

	// Corrupt config file populates ParseError.File in Error() on Load and Update.
	badPath := filepath.Join(confDir, "broken")
	writeFile(t, badPath, "bogus syntax\n", 0o600)
	_, err = store.Load("broken")
	assertErrIs(t, err, ErrInvalidSyntax)
	parseErr, ok := errors.AsType[*ParseError](err)
	wantSuffix := filepath.Join("config", "broken")
	if !ok || !strings.HasSuffix(parseErr.File, wantSuffix) || !strings.Contains(parseErr.Error(), wantSuffix) {
		t.Fatalf("expected ParseError with File suffix %q, got %v", wantSuffix, err)
	}
	_, err = store.Update(context.Background(), "broken", func(*Package) error { return nil })
	assertErrIs(t, err, ErrInvalidSyntax)

	// Non-regular target (directory) is treated as ErrNotFound.
	mustNilErr(t, os.MkdirAll(filepath.Join(confDir, "dirpkg"), 0o700))
	_, err = store.Load("dirpkg")
	assertErrIs(t, err, ErrNotFound)
	_, err = store.ExportRaw("dirpkg")
	assertErrIs(t, err, ErrNotFound)
}

func TestStoreRestoreRawNewNoOpAndCancel(t *testing.T) {
	store, confDir, _, deltaDir := newTestStore(t)
	raw := []byte("config item 'a'\n\toption k 'v'\n")

	// RestoreRaw creates a new package file with configured mode.
	mustNilErr(t, store.RestoreRaw(context.Background(), "created", raw))
	target := filepath.Join(confDir, "created")
	oldTime := time.Now().Add(-5 * time.Minute)
	mustNilErr(t, os.Chtimes(target, oldTime, oldTime))
	beforeStat, err := os.Stat(target)
	mustNilErr(t, err)

	// Restoring identical bytes skips rewriting config file while still truncating delta.
	writeFile(t, filepath.Join(deltaDir, "created"), "created.a.k='dirty'\n", 0o600)
	mustNilErr(t, store.RestoreRaw(context.Background(), "created", raw))
	assertSameMtimeAndInode(t, target, beforeStat)
	assertDeltaTruncated(t, filepath.Join(deltaDir, "created"))

	// DeltaReject blocks RestoreRaw when dirty delta exists.
	writeFile(t, filepath.Join(deltaDir, "created"), "created.a.k='dirty'\n", 0o600)
	rejectStore := NewStore(WithConfDir(confDir), WithConf2Dir(""), WithDeltaDir(deltaDir), WithDeltaPolicy(DeltaReject))
	assertErrIs(t, rejectStore.RestoreRaw(context.Background(), "created", raw), ErrDirtyDelta)

	// Invalid names and pre-/in-callback cancelled contexts.
	_, err = store.Update(context.Background(), "../bad", func(*Package) error { return nil })
	assertErrIs(t, err, ErrInvalidName)
	_, err = store.ExportRaw("../bad")
	assertErrIs(t, err, ErrInvalidName)
	assertErrIs(t, store.RestoreRaw(context.Background(), "../bad", raw), ErrInvalidName)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = store.Update(canceledCtx, "created", func(*Package) error { return nil })
	assertErrIs(t, err, context.Canceled)
	assertErrIs(t, store.RestoreRaw(canceledCtx, "created", raw), context.Canceled)

	inCbCtx, inCbCancel := context.WithCancel(context.Background())
	_, err = store.Update(inCbCtx, "created", func(p *Package) error {
		s, _ := p.Section("a")
		_ = s.Set("k", "should_not_commit")
		inCbCancel()

		return nil
	})
	assertErrIs(t, err, context.Canceled)
	assertSameMtimeAndInode(t, target, beforeStat)
}

func TestStorePackagesBrokenSymlinksAndMissingDir(t *testing.T) {
	store, confDir, _, _ := newTestStore(t)
	mustNilErr(t, os.Symlink(filepath.Join(t.TempDir(), "does_not_exist"), filepath.Join(confDir, "dangling")))
	mustNilErr(t, os.Symlink(t.TempDir(), filepath.Join(confDir, "dirlink")))
	pkgs, err := store.Packages()
	mustNilErr(t, err)
	if len(pkgs) != 0 {
		t.Fatalf("expected broken/dir symlinks to be skipped, got %v", pkgs)
	}

	missingStore := NewStore(WithConfDir(filepath.Join(t.TempDir(), "nope")), WithConf2Dir(""), WithDeltaDir(""))
	_, err = missingStore.Packages()
	if err == nil {
		t.Error("expected error from Packages() on missing ConfDir")
	}
	_, err = missingStore.Update(context.Background(), "x", func(*Package) error { return nil })
	if err == nil {
		t.Error("expected error from Update() on missing ConfDir")
	}
}

func TestStoreUnlinkedWhileWaiting(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix flock required")
	}
	store, confDir, _, _ := newTestStore(t)
	target := filepath.Join(confDir, "vanish")
	writeFile(t, target, "config item 'a'\n\toption v '1'\n", 0o600)

	holder, err := os.OpenFile(target, os.O_RDWR, 0)
	mustNilErr(t, err)
	mustNilErr(t, flockFile(context.Background(), holder, true))

	done := make(chan error, 1)
	go func() {
		_, updErr := store.Update(context.Background(), "vanish", func(p *Package) error {
			s, addErr := p.AddSection("item", "reborn")
			if addErr != nil {
				return addErr
			}

			return s.Set("v", "2")
		})
		done <- updErr
	}()
	time.Sleep(20 * time.Millisecond)
	mustNilErr(t, os.Remove(target))
	unlockAndClose(holder)
	mustNilErr(t, <-done)

	pkg, err := store.Load("vanish")
	mustNilErr(t, err)
	reborn, ok := pkg.Section("reborn")
	if !ok {
		t.Fatal("expected recreated section 'reborn'")
	}
	assertScalar(t, reborn, "v", "2")
}

func TestStoreReadOnlyDirAtomicWriteFails(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("non-root unix directory permissions required")
	}
	store, confDir, _, _ := newTestStore(t)
	writeFile(t, filepath.Join(confDir, "ro"), "config item 'a'\n\toption v '1'\n", 0o600)

	//nolint:gosec // G302: directory needs execute bit (0500) for traversal while forbidding temp-file creation
	mustNilErr(t, os.Chmod(confDir, 0o500))
	//nolint:gosec // G302: restore owner rwx (0700) so t.TempDir() cleanup succeeds
	t.Cleanup(func() { _ = os.Chmod(confDir, 0o700) })

	_, err := store.Update(context.Background(), "ro", func(p *Package) error {
		s, _ := p.Section("a")

		return s.Set("v", "2")
	})
	if err == nil {
		t.Error("expected Update in read-only directory to fail")
	}
	err = store.RestoreRaw(context.Background(), "ro", []byte("config item 'a'\n\toption v '3'\n"))
	if err == nil {
		t.Error("expected RestoreRaw in read-only directory to fail")
	}
}

func assertSameMtimeAndInode(t *testing.T, target string, before os.FileInfo) {
	t.Helper()
	after, err := os.Stat(target)
	mustNilErr(t, err)
	if !os.SameFile(before, after) {
		t.Error("no-op Update replaced inode; expected zero disk writes")
	}
	if !before.ModTime().Equal(after.ModTime()) {
		t.Errorf("no-op Update modified mtime: %v -> %v", before.ModTime(), after.ModTime())
	}
}

func assertNotExists(t *testing.T, path string) {
	t.Helper()
	_, err := os.Stat(path)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected %s not to exist, stat err = %v", path, err)
	}
}

func assertDeltaTruncated(t *testing.T, deltaPath string) {
	t.Helper()
	data, err := os.ReadFile(deltaPath)
	mustNilErr(t, err)
	if len(data) != 0 {
		t.Errorf("delta file should be truncated to 0 bytes, got %q", data)
	}
}

func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	err := os.WriteFile(path, []byte(content), mode)
	if err != nil {
		t.Fatalf("WriteFile(%s): %v", path, err)
	}
	err = os.Chmod(path, mode)
	if err != nil {
		t.Fatalf("Chmod(%s): %v", path, err)
	}
}
