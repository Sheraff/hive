package backup

import (
	"bytes"
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/portable"
)

func TestFolderNeedCoversTheArchive(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{
		".hidden":                       "secret",
		"a/b/c.txt":                     strings.Repeat("c", 1000),
		"a/" + strings.Repeat("n", 200): "long name",
		"empty/.keep":                   "",
		"big.bin":                       strings.Repeat("x", 70_000),
	})
	if err := os.Mkdir(filepath.Join(dir, "void"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a/b/c.txt", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(dir, "big.bin"), filepath.Join(dir, "a", "same.bin")); err != nil {
		t.Fatal(err)
	}
	need, err := folderNeed(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	if err := portable.Export(context.Background(), dir, true, &archive); err != nil {
		t.Fatal(err)
	}
	if size := int64(archive.Len()); need < size+size/16+1<<20 {
		t.Fatalf("the archive takes %d bytes, the estimate with its growth margin is %d", size, need)
	}
	// The second name of big.bin adds a header, not its data again.
	if need > int64(archive.Len())+int64(archive.Len())/2+2<<20 {
		t.Fatalf("the estimate %d is far above the archive's %d", need, archive.Len())
	}
}

func TestFolderNeedCountsLinkedDataOnceAndFollowsNoLink(t *testing.T) {
	data := strings.Repeat("x", 1<<20)
	two := t.TempDir()
	writeTree(t, two, map[string]string{"a": data, "b": data})
	linked := t.TempDir()
	writeTree(t, linked, map[string]string{"a": data})
	if err := os.Link(filepath.Join(linked, "a"), filepath.Join(linked, "b")); err != nil {
		t.Fatal(err)
	}
	// A link to a large folder elsewhere is not followed.
	outside := t.TempDir()
	writeTree(t, outside, map[string]string{"huge": strings.Repeat("y", 4<<20)})
	if err := os.Symlink(outside, filepath.Join(linked, "elsewhere")); err != nil {
		t.Fatal(err)
	}
	a, err := folderNeed(context.Background(), two)
	if err != nil {
		t.Fatal(err)
	}
	b, err := folderNeed(context.Background(), linked)
	if err != nil {
		t.Fatal(err)
	}
	if b >= a-1<<19 {
		t.Fatalf("a hard link or a symbolic link was counted with its data: %d, two files %d", b, a)
	}
}

func TestFolderNeedSparseAndOverflow(t *testing.T) {
	dir := t.TempDir()
	f, err := os.Create(filepath.Join(dir, "sparse"))
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	const size = 1 << 40
	if err := os.Truncate(f.Name(), size); err != nil {
		t.Skipf("no sparse file here: %v", err)
	}
	need, err := folderNeed(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if need < size {
		t.Fatalf("a sparse file of %d bytes counted %d", int64(size), need)
	}
	if addSat(math.MaxInt64-1, 2) != math.MaxInt64 || roundBlock(math.MaxInt64-3) != math.MaxInt64 || roundBlock(1) != tarBlock || roundBlock(0) != 0 {
		t.Fatal("sizes overflow")
	}
}

func TestFolderNeedFailures(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{"a/b": "x"})
	if _, err := folderNeed(ctx, dir); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}
	if _, err := folderNeed(context.Background(), filepath.Join(dir, "a", "b")); err == nil {
		t.Fatal("a file was sized as a folder")
	}
	if _, err := folderNeed(context.Background(), dir+"/../"+filepath.Base(dir)); err == nil {
		t.Fatal("an unclean path was accepted")
	}
	if os.Geteuid() != 0 {
		closed := filepath.Join(dir, "a")
		os.Chmod(closed, 0)
		t.Cleanup(func() { os.Chmod(closed, 0o755) })
		if _, err := folderNeed(context.Background(), dir); err == nil {
			t.Fatal("an unreadable folder was not reported")
		}
	}
}

func available(dir string) int64 {
	_, free, _, err := fileSystem(dir)
	if err != nil {
		panic(err)
	}
	return free
}

func TestPrepareReservesTheSharedFolders(t *testing.T) {
	f := newFixture(t)
	root := privateDir(t)
	if _, err := prepare(t, f, root); err != nil {
		t.Fatal(err)
	}
	need, err := folderNeed(context.Background(), f.vault)
	if err != nil {
		t.Fatal(err)
	}
	if free := available(root); f.lastCapture.Available <= 0 || f.lastCapture.Available > free-need+64<<20 {
		t.Fatalf("the service was told %d bytes are free; %d are, and the vault needs %d", f.lastCapture.Available, free, need)
	}
	if sizes := f.lastCapture.SharedBytes; len(sizes) != 1 || sizes["notes/shared/vault"] != need {
		t.Fatal(sizes)
	}
}

func TestPrepareRefusesSharedFoldersTooLargeBeforeAnyStop(t *testing.T) {
	f := newFixture(t)
	root := privateDir(t)
	big, err := os.Create(filepath.Join(f.vault, "big"))
	if err != nil {
		t.Fatal(err)
	}
	big.Close()
	if err := os.Truncate(big.Name(), available(root)+1<<30); err != nil {
		t.Skipf("no sparse file here: %v", err)
	}
	_, err = Prepare(context.Background(), f.plan, root, true, f, func(Plan) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "may need") || !strings.Contains(err.Error(), "Nothing was copied or stopped") {
		t.Fatalf("got %v", err)
	}
	if f.captures != 0 {
		t.Fatal("the service was asked to capture")
	}
	nothingPublished(t, root)
}

func TestRestoreSyncsTheParentOfANewFolder(t *testing.T) {
	ctx, f, r, tg := restoreSetup(t)
	old := syncParent
	t.Cleanup(func() { syncParent = old })
	var synced []string
	syncParent = func(dir string) error { synced = append(synced, dir); return old(dir) }
	if _, err := Restore(ctx, r.Directory, tg.receipt, false, tg.local, f); err != nil {
		t.Fatal(err)
	}
	if len(synced) != 1 || synced[0] != filepath.Dir(tg.vault) {
		t.Fatalf("synced %v", synced)
	}

	// An empty folder that was already there is not new.
	ctx, f, r, tg = restoreSetup(t)
	os.Mkdir(tg.vault, 0o700)
	synced = nil
	if _, err := Restore(ctx, r.Directory, tg.receipt, false, tg.local, f); err != nil {
		t.Fatal(err)
	}
	if len(synced) != 0 {
		t.Fatalf("synced %v", synced)
	}

	ctx, f, r, tg = restoreSetup(t)
	syncParent = func(string) error { return errors.New("I/O error") }
	if _, err := Restore(ctx, r.Directory, tg.receipt, false, tg.local, f); err == nil || !strings.Contains(err.Error(), "I/O error") || !strings.Contains(err.Error(), "writing into "+tg.vault) {
		t.Fatalf("got %v", err)
	}
}
