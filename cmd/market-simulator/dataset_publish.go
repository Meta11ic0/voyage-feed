package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"voyage-feed/dataset"
)

// 注入边界只用于故障测试；生产默认值全部执行真实文件系统操作。
type pairPublishOps struct {
	write   func(string, []byte) error
	syncDir func(string) error
	rename  func(string, string) error
}

func writeSyncedFile(path string, body []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return err
	}
	if _, err = f.Write(body); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
func syncDirectory(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func publishDatasetPair(dest string, body, report []byte, ops pairPublishOps) error {
	if err := pairPublishingSupported(); err != nil {
		return err
	}
	if ops.write == nil {
		ops.write = writeSyncedFile
	}
	if ops.syncDir == nil {
		ops.syncDir = syncDirectory
	}
	if ops.rename == nil {
		ops.rename = renamePairNoReplace
	}
	dest = filepath.Clean(dest)
	parent := filepath.Dir(dest)
	if err := os.MkdirAll(parent, 0755); err != nil {
		return err
	}
	staging, err := os.MkdirTemp(parent, ".dataset-staging-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	names := []string{"dataset.json", "dataset.report.json"}
	bodies := [][]byte{body, report}
	for i, name := range names {
		path := filepath.Join(staging, name)
		if err := ops.write(path, bodies[i]); err != nil {
			return err
		}
		actual, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !bytes.Equal(actual, bodies[i]) {
			return fmt.Errorf("暂存文件读回不一致：%s", name)
		}
	}
	var release dataset.Release
	var audit dataset.Report
	if err := json.Unmarshal(body, &release); err != nil {
		return fmt.Errorf("发布JSON无效：%w", err)
	}
	if err := json.Unmarshal(report, &audit); err != nil {
		return fmt.Errorf("报告JSON无效：%w", err)
	}
	if release.SchemaVersion != 1 || release.DatasetID == "" || len(release.Instruments) == 0 || audit.InstrumentCount != len(release.Instruments) || audit.CutoffChapter != release.CutoffChapter {
		return fmt.Errorf("发布文件与报告人数、版本或截止章校验失败")
	}
	if err := os.Chmod(staging, 0755); err != nil {
		return err
	}
	if err := ops.syncDir(staging); err != nil {
		return err
	}
	if err := ops.rename(staging, dest); err != nil {
		return fmt.Errorf("版本目录发布失败（目标不得已存在）：%w", err)
	}
	if err := ops.syncDir(parent); err != nil {
		return fmt.Errorf("目录已发布，但父目录持久性确认失败：%w", err)
	}
	return nil
}
