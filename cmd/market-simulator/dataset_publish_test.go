//go:build linux

package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

var pairBody = []byte(`{"schema_version":1,"dataset_id":"test","cutoff_chapter":10,"instruments":[{"instrument_id":"x"}]}`)
var pairReport = []byte(`{"instrument_count":1,"cutoff_chapter":10}`)

func assertPair(t *testing.T, dest string) {
	t.Helper()
	for name, want := range map[string][]byte{"dataset.json": pairBody, "dataset.report.json": pairReport} {
		got, err := os.ReadFile(filepath.Join(dest, name))
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s: %s %v", name, got, err)
		}
	}
}
func assertNoStaging(t *testing.T, parent string) {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(parent, ".dataset-staging-*"))
	if err != nil || len(found) != 0 {
		t.Fatalf("遗留暂存 %v %v", found, err)
	}
}

func TestPublishDatasetPairConcurrentNoReplace(t *testing.T) {
	parent := t.TempDir()
	dest := filepath.Join(parent, "version")
	var successes atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if publishDatasetPair(dest, pairBody, pairReport, pairPublishOps{}) == nil {
				successes.Add(1)
			}
		}()
	}
	wg.Wait()
	if successes.Load() != 1 {
		t.Fatalf("并发发布成功%d次", successes.Load())
	}
	assertPair(t, dest)
	assertNoStaging(t, parent)
}
func TestPublishDatasetPairExistingTargetUnchanged(t *testing.T) {
	for _, kind := range []string{"empty_directory", "nonempty_directory", "file", "symlink", "valid_symlink"} {
		t.Run(kind, func(t *testing.T) {
			parent := t.TempDir()
			dest := filepath.Join(parent, "version")
			switch kind {
			case "empty_directory":
				if err := os.Mkdir(dest, 0755); err != nil {
					t.Fatal(err)
				}
			case "nonempty_directory":
				if err := os.Mkdir(dest, 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dest, "keep"), []byte("original"), 0644); err != nil {
					t.Fatal(err)
				}
			case "valid_symlink":
				target := filepath.Join(parent, "target")
				if err := os.Mkdir(target, 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, dest); err != nil {
					t.Fatal(err)
				}
			case "file":
				if err := os.WriteFile(dest, []byte("original"), 0644); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				if err := os.Symlink("missing", dest); err != nil {
					t.Fatal(err)
				}
			}
			before, err := os.Lstat(dest)
			if err != nil {
				t.Fatal(err)
			}
			if err := publishDatasetPair(dest, pairBody, pairReport, pairPublishOps{}); err == nil {
				t.Fatal("覆盖既有目标")
			}
			after, err := os.Lstat(dest)
			if err != nil || !os.SameFile(before, after) {
				t.Fatalf("既有目标改变: %v", err)
			}
			if kind == "file" {
				got, _ := os.ReadFile(dest)
				if string(got) != "original" {
					t.Fatal("既有内容改变")
				}
			}
			if kind == "symlink" {
				got, _ := os.Readlink(dest)
				if got != "missing" {
					t.Fatal("链接改变")
				}
			}
			if kind == "nonempty_directory" {
				got, err := os.ReadFile(filepath.Join(dest, "keep"))
				if err != nil || string(got) != "original" {
					t.Fatal("既有目录内容改变")
				}
			}
			if kind == "valid_symlink" {
				got, err := os.Readlink(dest)
				if err != nil || got != filepath.Join(parent, "target") {
					t.Fatal("有效链接改变")
				}
				files, err := os.ReadDir(got)
				if err != nil || len(files) != 0 {
					t.Fatal("链接目标被写入")
				}
			}
			assertNoStaging(t, parent)
		})
	}
}
func TestPublishDatasetPairFailuresAreInvisible(t *testing.T) {
	failure := errors.New("injected")
	cases := []struct {
		name         string
		ops          pairPublishOps
		body, report []byte
	}{
		{name: "second_write", ops: pairPublishOps{write: func(path string, b []byte) error {
			if strings.HasSuffix(path, "dataset.report.json") {
				return failure
			}
			return writeSyncedFile(path, b)
		}}},
		{name: "readback_mismatch", ops: pairPublishOps{write: func(path string, b []byte) error {
			return writeSyncedFile(path, append(append([]byte(nil), b...), ' '))
		}}},
		{name: "staging_sync", ops: pairPublishOps{syncDir: func(string) error { return failure }}},
		{name: "rename", ops: pairPublishOps{rename: func(string, string) error { return failure }}},
		{name: "invalid_json", body: []byte(`{`)},
		{name: "pair_mismatch", report: []byte(`{"instrument_count":2,"cutoff_chapter":10}`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parent := t.TempDir()
			dest := filepath.Join(parent, "version")
			body, report := tc.body, tc.report
			if body == nil {
				body = pairBody
			}
			if report == nil {
				report = pairReport
			}
			if err := publishDatasetPair(dest, body, report, tc.ops); err == nil {
				t.Fatal("故障未失败")
			}
			if _, err := os.Lstat(dest); !os.IsNotExist(err) {
				t.Fatalf("失败暴露目标: %v", err)
			}
			assertNoStaging(t, parent)
		})
	}
}
func TestPublishDatasetPairParentSyncFailureKeepsPublished(t *testing.T) {
	parent := t.TempDir()
	dest := filepath.Join(parent, "version")
	err := publishDatasetPair(dest, pairBody, pairReport, pairPublishOps{syncDir: func(path string) error {
		if path == parent {
			return errors.New("injected")
		}
		return syncDirectory(path)
	}})
	if err == nil || !strings.Contains(err.Error(), "目录已发布") {
		t.Fatalf("发布状态不明确: %v", err)
	}
	assertPair(t, dest)
	assertNoStaging(t, parent)
}

func TestRunBuildOutputModes(t *testing.T) {
	input := []string{"--characters", "../../data/dev-src/characters.html", "--appearances", "../../data/dev-src/appearances.csv", "--rankings", "../../data/dev-src/rankings.html", "--source-manifest", "../../data/dev-src/sources.json", "--overrides", "../../data/dev-src/overrides.json", "--cutoff-chapter", "10"}
	parent := t.TempDir()
	var stderr bytes.Buffer
	for _, extra := range [][]string{nil, {"--out", "x.json", "--out-dir", "x"}} {
		if code := runBuild(append(append([]string(nil), input...), extra...), &stderr); code != 2 {
			t.Fatalf("输出模式冲突退出%d %s", code, &stderr)
		}
	}
	dest := filepath.Join(parent, "v1")
	stderr.Reset()
	if code := runBuild(append(append([]string(nil), input...), "--out-dir", dest), &stderr); code != 0 {
		t.Fatalf("新目录导出%d %s", code, &stderr)
	}
	legacy := filepath.Join(parent, "legacy.json")
	if code := runBuild(append(append([]string(nil), input...), "--out", legacy), &stderr); code != 0 {
		t.Fatalf("兼容导出%d %s", code, &stderr)
	}
	for newName, oldName := range map[string]string{"dataset.json": "legacy.json", "dataset.report.json": "legacy.report.json"} {
		got, e1 := os.ReadFile(filepath.Join(dest, newName))
		want, e2 := os.ReadFile(filepath.Join(parent, oldName))
		if e1 != nil || e2 != nil || !bytes.Equal(got, want) {
			t.Fatalf("新旧导出字节不一致 %s %v %v", newName, e1, e2)
		}
	}
	if code := runBuild(append(append([]string(nil), input...), "--out-dir", dest), &stderr); code != 1 {
		t.Fatalf("重复目录未拒绝 %d", code)
	}
	assertNoStaging(t, parent)
}
