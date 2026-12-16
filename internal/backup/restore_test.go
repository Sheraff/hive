package backup

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/portable"
)

// honestRestore imports like a correct service: every artifact once, the
// owner's shared folder through the owner.
func (f *fixture) honestRestore(ctx context.Context, req RestoreRequest, src Source) (RecoveryResult, error) {
	sum, err := ManifestSum(req.Manifest)
	if err != nil {
		return RecoveryResult{}, err
	}
	res := RecoveryResult{Phase: "held", Generation: req.Manifest.Generation, ManifestSHA256: sum}
	if req.DryRun {
		return res, nil
	}
	f.imports = map[string][]byte{}
	for _, a := range req.Manifest.Artifacts {
		if a.ID == "notes/shared/vault" {
			err = src(a.ID, nil)
		} else {
			err = src(a.ID, func(r io.Reader) error {
				data, err := io.ReadAll(r)
				f.imports[a.ID] = data
				return err
			})
		}
		if err != nil {
			return res, err
		}
		res.Stores = append(res.Stores, a.ID)
	}
	res.Phase = "ready"
	return res, nil
}

type target struct {
	receipt string
	local   Local
	vault   string // where the vault is restored on the new machine
}

// newTarget is a recovery target for r: the receipt of the external
// system and a local plan that puts the vault somewhere else.
func newTarget(t *testing.T, f *fixture, r Result) *target {
	t.Helper()
	home := t.TempDir()
	tg := &target{receipt: filepath.Join(t.TempDir(), "receipt.json"), vault: filepath.Join(home, "Vault")}
	body := `{"schema":2,"generation":"` + r.Generation + `","manifestSHA256":"` + r.ManifestSHA256 + `","external":["logs/bind/site/srv/logs","tunes/shared/music"]}`
	if err := os.WriteFile(tg.receipt, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	tg.local.Stores = slices.Clone(f.plan.Stores)
	for i, s := range tg.local.Stores {
		if s.ID == "notes/shared/vault" {
			tg.local.Stores[i].Path = tg.vault
		}
	}
	return tg
}

func sameTree(t *testing.T, a, b string) {
	t.Helper()
	var x, y bytes.Buffer
	if err := portable.Export(context.Background(), a, true, &x); err != nil {
		t.Fatal(err)
	}
	if err := portable.Export(context.Background(), b, true, &y); err != nil {
		t.Fatal(err)
	}
	sa, err := portable.Verify(context.Background(), &x)
	if err != nil {
		t.Fatal(err)
	}
	sb, err := portable.Verify(context.Background(), &y)
	if err != nil {
		t.Fatal(err)
	}
	if sa.SHA256 != sb.SHA256 || sa.Entries != sb.Entries || sa.Bytes != sb.Bytes {
		t.Fatalf("%s and %s differ: %+v %+v", a, b, sa, sb)
	}
}

func TestReceiptHasOneMeaning(t *testing.T) {
	const rest = `"generation":"point", "manifestSHA256":"hash", "schema":2}`
	for _, s := range []string{
		`{"schema":1,"external":[],` + rest,
		`{"Generation":"wrong","external":[],` + rest,
		`{"genera\u0074ion":"wrong","external":[],` + rest,
		`{"external":null,` + rest,
		`{` + rest,
	} {
		var r Receipt
		if err := decodeReceipt([]byte(s), &r); err == nil {
			t.Errorf("accepted %s", s)
		}
	}
	var r Receipt
	if err := decodeReceipt([]byte(" {\n \"external\": [], "+rest+"\n"), &r); err != nil || r.Generation != "point" || r.Schema != 2 {
		t.Fatal(r, err)
	}
}

func TestRestoreRoundTrip(t *testing.T) {
	f := newFixture(t)
	r, err := prepare(t, f, privateDir(t))
	if err != nil {
		t.Fatal(err)
	}
	tg := newTarget(t, f, r)
	dry, err := Restore(context.Background(), r.Directory, tg.receipt, true, tg.local, f)
	if err != nil {
		t.Fatal(err)
	}
	if !f.lastRestore.DryRun || dry.Phase != "held" || f.imports != nil {
		t.Fatalf("dry run %+v, imports %v", dry, f.imports)
	}
	if _, err := os.Lstat(tg.vault); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a dry run made the vault folder")
	}
	if f.lastRestore.Receipt.ManifestSHA256 != r.ManifestSHA256 || f.lastRestore.Manifest.Generation != r.Generation {
		t.Fatalf("request %+v", f.lastRestore.Receipt)
	}
	if _, err := Restore(context.Background(), filepath.Dir(r.Directory), tg.receipt, false, tg.local, f); err == nil || !strings.Contains(err.Error(), "exact generation") {
		t.Fatalf("restore followed LATEST: %v", err)
	}
	res, err := Restore(context.Background(), r.Directory, tg.receipt, false, tg.local, f)
	if err != nil {
		t.Fatal(err)
	}
	if res.Phase != "ready" || f.lastRestore.DryRun || len(f.imports) != 6 {
		t.Fatalf("result %+v, %d imports", res, len(f.imports))
	}
	sameTree(t, f.vault, tg.vault)
	for id, data := range f.imports {
		want, _ := os.ReadFile(artifactFile(r, id))
		if !bytes.Equal(data, want) {
			t.Errorf("%s was not supplied whole", id)
		}
	}
	// Never again over the restored folder.
	if _, err := Restore(context.Background(), r.Directory, tg.receipt, false, tg.local, f); err == nil || !strings.Contains(err.Error(), "never overwrites") {
		t.Fatalf("got %v", err)
	}
}

func TestRestoreAcceptsAnEmptyFolderOfTheOwner(t *testing.T) {
	_, f, r, tg := restoreSetup(t)
	os.Mkdir(tg.vault, 0o755)
	if _, err := Restore(context.Background(), r.Directory, tg.receipt, false, tg.local, f); err != nil {
		t.Fatal(err)
	}
	sameTree(t, f.vault, tg.vault)
}

func restoreSetup(t *testing.T) (context.Context, *fixture, Result, *target) {
	t.Helper()
	f, r := prepared(t)
	return context.Background(), f, r, newTarget(t, f, r)
}

func TestRestoreRefusesBeforeTheService(t *testing.T) {
	cases := map[string]struct {
		edit func(t *testing.T, f *fixture, r Result, tg *target)
		want string
	}{
		"no receipt": {func(t *testing.T, _ *fixture, _ Result, tg *target) { os.Remove(tg.receipt) }, "cannot read receipt"},
		"receipt is a link": {func(t *testing.T, _ *fixture, _ Result, tg *target) {
			other := tg.receipt + ".real"
			os.Rename(tg.receipt, other)
			os.Symlink(other, tg.receipt)
		}, "symbolic link"},
		"malformed receipt": {func(t *testing.T, _ *fixture, _ Result, tg *target) {
			os.WriteFile(tg.receipt, []byte(`{"schema":2,`), 0o600)
		}, "not valid"},
		"receipt with unknown field": {func(t *testing.T, _ *fixture, r Result, tg *target) {
			data, _ := os.ReadFile(tg.receipt)
			os.WriteFile(tg.receipt, bytes.Replace(data, []byte(`{"schema":2,`), []byte(`{"schema":2,"paths":["/"],`), 1), 0o600)
		}, "unknown field"},
		"two receipts": {func(t *testing.T, _ *fixture, _ Result, tg *target) {
			data, _ := os.ReadFile(tg.receipt)
			os.WriteFile(tg.receipt, append(data, data...), 0o600)
		}, "data after its end"},
		"receipt of another point": {func(t *testing.T, _ *fixture, r Result, tg *target) {
			data, _ := os.ReadFile(tg.receipt)
			os.WriteFile(tg.receipt, bytes.Replace(data, []byte(r.ManifestSHA256), []byte(strings.Repeat("0", 64)), 1), 0o600)
		}, "another manifest"},
		"receipt misses an input": {func(t *testing.T, _ *fixture, _ Result, tg *target) {
			data, _ := os.ReadFile(tg.receipt)
			os.WriteFile(tg.receipt, bytes.Replace(data, []byte(`,"tunes/shared/music"`), nil, 1), 0o600)
		}, `"tunes/shared/music" was restored`},
		"damaged generation": {func(t *testing.T, _ *fixture, r Result, _ *target) {
			os.Truncate(artifactFile(r, "tunes/volume/pg"), 10)
		}, "damaged"},
		"vault not configured": {func(t *testing.T, _ *fixture, _ Result, tg *target) {
			tg.local.Stores = slices.DeleteFunc(tg.local.Stores, func(s Store) bool { return s.ID == "notes/shared/vault" })
		}, "not in the installed configuration"},
		"vault declared otherwise": {func(t *testing.T, _ *fixture, _ Result, tg *target) {
			for i := range tg.local.Stores {
				if tg.local.Stores[i].ID == "notes/shared/vault" {
					tg.local.Stores[i].Policy, tg.local.Stores[i].External = PolicyFiles, true
				}
			}
		}, "declared differently"},
		"vault path relative": {func(t *testing.T, _ *fixture, _ Result, tg *target) {
			setVault(tg, "home/Vault")
		}, "clean absolute path"},
		"vault path unclean": {func(t *testing.T, _ *fixture, _ Result, tg *target) {
			setVault(tg, tg.vault+"/../Vault")
		}, "clean absolute path"},
		"vault is a view": {func(t *testing.T, _ *fixture, _ Result, tg *target) {
			setVault(tg, "/var/lib/hive/folders/editor/vault")
		}, "Hive view"},
		"vault not empty": {func(t *testing.T, _ *fixture, _ Result, tg *target) {
			writeTree(t, tg.vault, map[string]string{"newer.md": "keep me"})
		}, "never overwrites"},
		"vault is a link": {func(t *testing.T, _ *fixture, _ Result, tg *target) {
			empty := t.TempDir()
			os.Symlink(empty, tg.vault)
		}, "not a folder of yours"},
		"vault is a file": {func(t *testing.T, _ *fixture, _ Result, tg *target) {
			os.WriteFile(tg.vault, nil, 0o600)
		}, "not a folder of yours"},
		"vault parent missing": {func(t *testing.T, _ *fixture, _ Result, tg *target) {
			setVault(tg, filepath.Join(tg.vault, "deeper", "Vault"))
		}, "parent"},
		"vault parent is a link": {func(t *testing.T, _ *fixture, _ Result, tg *target) {
			link := filepath.Join(t.TempDir(), "link")
			if err := os.Symlink(t.TempDir(), link); err != nil {
				t.Fatal(err)
			}
			setVault(tg, filepath.Join(link, "Vault"))
		}, "parent"},
		"vault parent is a file": {func(t *testing.T, _ *fixture, _ Result, tg *target) {
			file := filepath.Join(t.TempDir(), "file")
			os.WriteFile(file, nil, 0o600)
			setVault(tg, filepath.Join(file, "Vault"))
		}, "not a folder"},
		"vault parent read-only": {func(t *testing.T, _ *fixture, _ Result, tg *target) {
			lock(t, filepath.Dir(tg.vault), 0o500)
		}, "not writable"},
		"vault parent not searchable": {func(t *testing.T, _ *fixture, _ Result, tg *target) {
			lock(t, filepath.Dir(tg.vault), 0o600)
		}, "permission denied"},
		"vault read-only": {func(t *testing.T, _ *fixture, _ Result, tg *target) {
			os.Mkdir(tg.vault, 0o700)
			lock(t, tg.vault, 0o500)
		}, "not writable"},
		"vault inside an external folder": {func(t *testing.T, _ *fixture, _ Result, tg *target) {
			for _, s := range tg.local.Stores {
				if s.ID == "tunes/shared/music" {
					setVault(tg, filepath.Join(s.Path, "Vault"))
				}
			}
		}, "overlap"},
		"vault does not fit": {func(t *testing.T, _ *fixture, _ Result, tg *target) {
			old := fileSystem
			fileSystem = func(path string) (uint64, int64, int64, error) {
				if path != filepath.Dir(tg.vault) {
					t.Errorf("sized %s, not the parent of the configured destination", path)
				}
				return 1, 1 << 20, 4096, nil
			}
			t.Cleanup(func() { fileSystem = old })
		}, "has only 1048576 free"},
		"external folder not restored": {func(t *testing.T, f *fixture, _ Result, tg *target) {
			for i := range tg.local.Stores {
				if tg.local.Stores[i].ID == "tunes/shared/music" {
					tg.local.Stores[i].Path = filepath.Join(t.TempDir(), "Music")
				}
			}
		}, "was not restored by the external system"},
		"local plan repeats a store": {func(t *testing.T, _ *fixture, _ Result, tg *target) {
			tg.local.Stores = append(tg.local.Stores, tg.local.Stores[0])
		}, "twice"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, f, r, tg := restoreSetup(t)
			c.edit(t, f, r, tg)
			for _, dry := range []bool{true, false} {
				_, err := Restore(ctx, r.Directory, tg.receipt, dry, tg.local, f)
				if err == nil || !strings.Contains(err.Error(), c.want) {
					t.Fatalf("dry run %v: got %v, want %q", dry, err, c.want)
				}
			}
			if f.restores != 0 {
				t.Fatal("the service was asked to restore")
			}
		})
	}
}

// lock sets the mode of dir for the rest of the test.
func lock(t *testing.T, dir string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(dir, mode); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
}

func setVault(tg *target, path string) {
	for i := range tg.local.Stores {
		if tg.local.Stores[i].ID == "notes/shared/vault" {
			tg.local.Stores[i].Path = path
		}
	}
	tg.vault = path
}

func TestDestinationsNeverOverlap(t *testing.T) {
	home := t.TempDir()
	plan := Plan{Stores: []Store{
		{ID: "a/shared/outer", Zone: "a", Kind: StoreShared, Name: "outer", Path: "/old/outer", Policy: PolicyCold},
		{ID: "b/shared/inner", Zone: "b", Kind: StoreShared, Name: "inner", Path: "/old/inner", Policy: PolicyCold},
	}}
	local := Local{Stores: slices.Clone(plan.Stores)}
	local.Stores[0].Path = filepath.Join(home, "x")
	local.Stores[1].Path = filepath.Join(home, "x", "y")
	if _, err := destinations(plan, local); err == nil {
		t.Fatal("nested destinations accepted")
	}
	local.Stores[1].Path = local.Stores[0].Path
	if _, err := destinations(plan, local); err == nil || !strings.Contains(err.Error(), "overlap") {
		t.Fatalf("got %v", err)
	}
	// Lexicographic neighbours without a trailing slash would miss x/y
	// when another destination, x-backup, sorts immediately after x.
	if err := os.Mkdir(local.Stores[0].Path, 0700); err != nil {
		t.Fatal(err)
	}
	local.Stores[1].Path = filepath.Join(home, "x", "y")
	local.Stores = append(local.Stores, Store{ID: "c/shared/other", Zone: "c", Kind: StoreShared, Name: "other", Policy: PolicyCold, Path: filepath.Join(home, "x-backup")})
	if _, err := destinations(Plan{Stores: local.Stores}, local); err == nil || !strings.Contains(err.Error(), "overlap") {
		t.Fatalf("nested destinations separated by another name: %v", err)
	}
}

func TestRestoreRefusesAWrongService(t *testing.T) {
	cases := map[string]struct {
		restore func(f *fixture, tg *target) func(context.Context, RestoreRequest, Source) (RecoveryResult, error)
		want    string
	}{
		"unknown artifact": {func(f *fixture, _ *target) func(context.Context, RestoreRequest, Source) (RecoveryResult, error) {
			return func(ctx context.Context, req RestoreRequest, src Source) (RecoveryResult, error) {
				return RecoveryResult{}, src("tunes/volume/sock", func(io.Reader) error { return nil })
			}
		}, "not an artifact of this generation"},
		"retried import": {func(f *fixture, _ *target) func(context.Context, RestoreRequest, Source) (RecoveryResult, error) {
			return func(ctx context.Context, req RestoreRequest, src Source) (RecoveryResult, error) {
				src("tunes/volume/pg", func(io.Reader) error { return errors.New("import failed") })
				return f.honestRestore(ctx, req, src)
			}
		}, "never retried"},
		"failure swallowed": {func(f *fixture, _ *target) func(context.Context, RestoreRequest, Source) (RecoveryResult, error) {
			return func(ctx context.Context, req RestoreRequest, src Source) (RecoveryResult, error) {
				src("tunes/volume/pg", nil)
				sum, _ := ManifestSum(req.Manifest)
				return RecoveryResult{Phase: "ready", Generation: req.Manifest.Generation, ManifestSHA256: sum}, nil
			}
		}, "restored by the service"},
		"service reads the owner folder": {func(f *fixture, _ *target) func(context.Context, RestoreRequest, Source) (RecoveryResult, error) {
			return func(ctx context.Context, req RestoreRequest, src Source) (RecoveryResult, error) {
				return RecoveryResult{}, src("notes/shared/vault", func(io.Reader) error { return nil })
			}
		}, "restored by its owner"},
		"skipped artifact": {func(f *fixture, _ *target) func(context.Context, RestoreRequest, Source) (RecoveryResult, error) {
			return func(ctx context.Context, req RestoreRequest, src Source) (RecoveryResult, error) {
				req.Manifest.Artifacts = req.Manifest.Artifacts[1:]
				res, err := f.honestRestore(ctx, req, src)
				res.ManifestSHA256 = f.lastRestore.Receipt.ManifestSHA256
				res.Generation = f.lastRestore.Manifest.Generation
				return res, err
			}
		}, "without importing " + ImageKey(imgA)},
		"not ready": {func(f *fixture, _ *target) func(context.Context, RestoreRequest, Source) (RecoveryResult, error) {
			return func(ctx context.Context, req RestoreRequest, src Source) (RecoveryResult, error) {
				res, err := f.honestRestore(ctx, req, src)
				res.Phase = "importing"
				return res, err
			}
		}, "not ready"},
		"other generation": {func(f *fixture, _ *target) func(context.Context, RestoreRequest, Source) (RecoveryResult, error) {
			return func(ctx context.Context, req RestoreRequest, src Source) (RecoveryResult, error) {
				res, err := f.honestRestore(ctx, req, src)
				res.ManifestSHA256 = strings.Repeat("0", 64)
				return res, err
			}
		}, "another generation"},
		"changed after verification": {func(f *fixture, _ *target) func(context.Context, RestoreRequest, Source) (RecoveryResult, error) {
			return func(ctx context.Context, req RestoreRequest, src Source) (RecoveryResult, error) {
				for _, a := range req.Manifest.Artifacts {
					if a.ID == "tunes/volume/pg" {
						name := filepath.Join(f.lastRestoreDir, a.Path)
						data, _ := os.ReadFile(name)
						data[100] ^= 1
						os.WriteFile(name, data, 0o600)
					}
				}
				var committed bool
				err := src("tunes/volume/pg", func(r io.Reader) error {
					if _, err := io.ReadAll(r); err != nil {
						return err
					}
					committed = true
					return nil
				})
				if committed {
					return RecoveryResult{}, errors.New("the consumer committed changed data")
				}
				return RecoveryResult{}, err
			}
		}, "changed since it was verified"},
		"owner folder changed concurrently": {func(f *fixture, tg *target) func(context.Context, RestoreRequest, Source) (RecoveryResult, error) {
			return func(ctx context.Context, req RestoreRequest, src Source) (RecoveryResult, error) {
				os.Mkdir(tg.vault, 0o700)
				os.WriteFile(filepath.Join(tg.vault, "meanwhile.md"), nil, 0o600)
				return RecoveryResult{}, src("notes/shared/vault", nil)
			}
		}, "never overwrites"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, f, r, tg := restoreSetup(t)
			f.lastRestoreDir = r.Directory
			f.restore = c.restore(f, tg)
			_, err := Restore(ctx, r.Directory, tg.receipt, false, tg.local, f)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
		})
	}
}

func TestRestoreDryRunReadsNothing(t *testing.T) {
	ctx, f, r, tg := restoreSetup(t)
	f.restore = func(ctx context.Context, req RestoreRequest, src Source) (RecoveryResult, error) {
		return RecoveryResult{}, src(ImageKey(imgA), func(io.Reader) error { return nil })
	}
	if _, err := Restore(ctx, r.Directory, tg.receipt, true, tg.local, f); err == nil || !strings.Contains(err.Error(), "dry run reads no artifact") {
		t.Fatalf("got %v", err)
	}
}

func TestRestoreReportsAPartialOwnerImport(t *testing.T) {
	ctx, f, r, tg := restoreSetup(t)
	old := importFolder
	importFolder = func(ctx context.Context, dir string, r io.Reader) error {
		os.WriteFile(filepath.Join(dir, "half"), nil, 0o600)
		return errors.New("disk full")
	}
	t.Cleanup(func() { importFolder = old })
	_, err := Restore(ctx, r.Directory, tg.receipt, false, tg.local, f)
	if err == nil || !strings.Contains(err.Error(), "disk full") || !strings.Contains(err.Error(), "writing into "+tg.vault) {
		t.Fatalf("got %v", err)
	}
}

func TestRestoreChecksWhatAConsumerLeaves(t *testing.T) {
	ctx, f, r, tg := restoreSetup(t)
	f.restore = func(ctx context.Context, req RestoreRequest, src Source) (RecoveryResult, error) {
		name := artifactFile(r, ImageKey(imgB))
		data, _ := os.ReadFile(name)
		data[len(data)-1] ^= 1
		os.WriteFile(name, data, 0o600)
		// A consumer that stops early still gets the whole file checked.
		return RecoveryResult{}, src(ImageKey(imgB), func(r io.Reader) error {
			_, err := r.Read(make([]byte, 4))
			return err
		})
	}
	if _, err := Restore(ctx, r.Directory, tg.receipt, false, tg.local, f); err == nil || !strings.Contains(err.Error(), "changed since it was verified") {
		t.Fatalf("got %v", err)
	}
}

func folderArtifact(id string, size, bytes int64, entries int) Artifact {
	return Artifact{ID: id, Size: size, Tree: &portable.Summary{Entries: entries, Bytes: bytes}}
}

func TestOwnerSpaceAddsUpByFileSystem(t *testing.T) {
	home := t.TempDir()
	_, free, _, err := fileSystem(home)
	if err != nil {
		t.Fatal(err)
	}
	if free < 64<<20 {
		t.Skip("too little free space to measure")
	}
	// Each folder needs a little more than half of what is free: alone it
	// fits, both on one file system do not.
	a := folderArtifact("a/shared/one", free/2, 0, 1)
	b := folderArtifact("b/shared/two", free/2, 0, 1)
	arts := []Artifact{a, b, folderArtifact("c/shared/ext", math.MaxInt64, 0, 1)}
	one := map[string]string{a.ID: filepath.Join(home, "one")}
	if err := ownerSpace(one, arts); err != nil {
		t.Fatalf("one folder refused: %v", err)
	}
	os.Mkdir(filepath.Join(home, "two"), 0o700)
	both := map[string]string{a.ID: filepath.Join(home, "one"), b.ID: filepath.Join(home, "two")}
	if err := ownerSpace(both, arts); err == nil || !strings.Contains(err.Error(), "a/shared/one, b/shared/two may need") {
		t.Fatalf("got %v", err)
	}
}

func TestOwnerSpaceGuardsItsSums(t *testing.T) {
	home := t.TempDir()
	for _, a := range []Artifact{
		folderArtifact("a/shared/one", math.MaxInt64, 0, 1),
		folderArtifact("a/shared/one", 1, math.MaxInt64, math.MaxInt),
		folderArtifact("a/shared/one", 1, 1, math.MaxInt),
	} {
		err := ownerSpace(map[string]string{a.ID: filepath.Join(home, "one")}, []Artifact{a})
		if err == nil || !strings.Contains(err.Error(), "may need 9223372036854775807 bytes") {
			t.Fatalf("%+v: got %v", a.Tree, err)
		}
	}
	err := ownerSpace(map[string]string{"a/shared/one": filepath.Join(home, "one")}, nil)
	if err == nil || !strings.Contains(err.Error(), "no archive") {
		t.Fatalf("got %v", err)
	}
	err = ownerSpace(map[string]string{"a/shared/one": filepath.Join(home, "gone", "one")}, []Artifact{folderArtifact("a/shared/one", 1, 1, 1)})
	if err == nil || !strings.Contains(err.Error(), "cannot size") {
		t.Fatalf("got %v", err)
	}
}

func TestExtractNeedCoversSmallFiles(t *testing.T) {
	// A thousand empty files take a block each, more than their archive.
	a := folderArtifact("a/shared/one", 1000*1024, 0, 1000)
	if n := extractNeed(a, 4096); n < 1000*4096 {
		t.Fatalf("need %d", n)
	}
	if n := extractNeed(folderArtifact("a/shared/one", 10<<20, 10<<20, 1), 4096); n < 10<<20+10<<16 {
		t.Fatalf("need %d has no margin", n)
	}
}

func TestZoneSpaceIncludesConcurrentLoadsAndOwnerFolders(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	const mb = int64(1 << 20)
	var zoneFree int64
	shared := true
	original := fileSystem
	t.Cleanup(func() { fileSystem = original })
	fileSystem = func(dir string) (uint64, int64, int64, error) {
		switch dir {
		case root:
			return 1, zoneFree, 4096, nil
		case home:
			if shared {
				return 1, zoneFree, 4096, nil
			}
			return 2, 500 * mb, 4096, nil
		}
		t.Fatalf("unexpected disk %q", dir)
		return 0, 0, 0, nil
	}
	stores := []Store{
		{ID: "a/volume/data", Kind: StoreVolume, Policy: PolicyCold},
		{ID: "b/shared/home", Path: home, Kind: StoreShared, Policy: PolicyCold},
		{ID: "b/shared/other", Path: "unrelated", Kind: StoreShared, Policy: PolicyFiles, External: true},
		{ID: "c/volume/temp", Kind: StoreVolume, Policy: PolicyDisposable},
	}
	artifacts := map[string]Artifact{
		stores[0].ID:         folderArtifact(stores[0].ID, 10*mb, 0, 1),
		stores[1].ID:         folderArtifact(stores[1].ID, 20*mb, 0, 1),
		ImageKey("first"):    {Size: 20 * mb},
		ImageKey("previous"): {Size: 10 * mb},
	}
	images := map[string][]string{"first": {"a", "b"}, "previous": {"b"}}
	check := func(mib int64, fits bool) {
		t.Helper()
		zoneFree = mib * mb
		err := CheckZoneSpace(filepath.Join(root, "zones"), stores, artifacts, images)
		if (err == nil) != fits || err != nil && !strings.Contains(err.Error(), "zone disk") {
			t.Fatalf("shared %t, %d MiB free, want fits=%t, got %v", shared, mib, fits, err)
		}
	}
	// 10 and 20 MiB trees with overhead, two copies of the 20 MiB
	// image, 10 MiB rollback, 40 MiB concurrent load and 64 MiB free.
	check(190, true)
	check(175, false)
	shared = false
	check(175, true)
	check(160, false)
	artifacts[ImageKey("first")] = Artifact{Size: math.MaxInt64}
	check(500, false)
}
