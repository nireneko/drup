package installer

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// maxBackups is the maximum number of config backups to retain.
var maxBackups = 5

// Backup naming. Directory backups are archives of drup-owned skill trees;
// file backups are copies of agent config files drup does not own.
const (
	dirBackupPrefix  = "drup-config-"
	dirBackupSuffix  = ".tar.gz"
	fileBackupPrefix = "drup-file-"
	fileBackupSuffix = ".bak"
)

// backupDir returns the backup directory path. Package-level var for testability.
var backupDir = func() string {
	home, err := homeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "drup", "backups")
}

// BackupConfig creates a tar.gz backup of the config directory before overwriting.
// It keeps the last maxBackups backups and skips if content is identical to the latest.
func BackupConfig(configDirPath string) error {
	if _, err := os.Stat(configDirPath); os.IsNotExist(err) {
		return nil // nothing to backup
	}

	bDir := backupDir()
	if bDir == "" {
		return fmt.Errorf("cannot determine backup directory")
	}
	if err := os.MkdirAll(bDir, 0o755); err != nil {
		return fmt.Errorf("create backup dir: %w", err)
	}

	// Check if content is identical to latest backup (dedup).
	latestBackup := findLatestBackup(bDir)
	if latestBackup != "" && isIdentical(configDirPath, latestBackup) {
		return nil // skip — identical content
	}

	// Create tar.gz backup.
	timestamp := time.Now().Format("20060102-150405.000000000")
	backupName := dirBackupPrefix + timestamp + dirBackupSuffix
	backupPath := filepath.Join(bDir, backupName)

	if err := createTarGz(backupPath, configDirPath); err != nil {
		os.Remove(backupPath)
		return fmt.Errorf("create backup: %w", err)
	}

	// Prune old backups beyond retention limit.
	pruneBackups(bDir, dirBackupPrefix, dirBackupSuffix, maxBackups)

	return nil
}

// BackupFile snapshots a single agent config file before drup rewrites it.
// These files (~/.claude.json, ~/.codex/config.toml) hold user settings drup
// does not own and cannot regenerate, unlike the skill trees BackupConfig
// archives. Retention and deduplication mirror BackupConfig, per file.
func BackupFile(path string) error {
	if path == "" {
		return nil
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // nothing to backup
		}
		return fmt.Errorf("read %s: %w", path, err)
	}

	bDir := backupDir()
	if bDir == "" {
		return fmt.Errorf("cannot determine backup directory")
	}
	if err := os.MkdirAll(bDir, 0o755); err != nil {
		return fmt.Errorf("create backup dir: %w", err)
	}

	prefix := fileBackupPrefix + backupFileSlug(path) + "-"
	backups := listBackups(bDir, prefix, fileBackupSuffix)
	if len(backups) > 0 {
		latest, err := os.ReadFile(backups[len(backups)-1])
		if err == nil && bytes.Equal(latest, data) {
			return nil // skip — identical content
		}
	}

	timestamp := time.Now().Format("20060102-150405.000000000")
	backupPath := filepath.Join(bDir, prefix+timestamp+fileBackupSuffix)
	if err := writeAtomic(backupPath, data); err != nil {
		return fmt.Errorf("create backup: %w", err)
	}

	pruneBackups(bDir, prefix, fileBackupSuffix, maxBackups)

	return nil
}

// backupFileSlug turns a config path into a filename-safe identifier so
// backups of different agent configs never collide.
func backupFileSlug(path string) string {
	base := strings.TrimPrefix(filepath.Base(path), ".")
	base = strings.ReplaceAll(base, string(os.PathSeparator), "-")
	if base == "" {
		return "config"
	}
	return base
}

func createTarGz(outputPath, sourceDir string) error {
	outFile, err := os.Create(outputPath)
	if err != nil {
		return err
	}
	defer outFile.Close()

	gzWriter := gzip.NewWriter(outFile)
	defer gzWriter.Close()

	tarWriter := tar.NewWriter(gzWriter)
	defer tarWriter.Close()

	return filepath.Walk(sourceDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		// Create relative path for tar entry.
		relPath, err := filepath.Rel(sourceDir, path)
		if err != nil {
			return err
		}
		if relPath == "." {
			return nil
		}
		// Symlinks are stored as links; sockets, devices and pipes have no
		// meaningful content to archive.
		var linkTarget string
		if info.Mode()&os.ModeSymlink != 0 {
			linkTarget, err = os.Readlink(path)
			if err != nil {
				return err
			}
		} else if !info.IsDir() && !info.Mode().IsRegular() {
			return nil
		}

		header, err := tar.FileInfoHeader(info, linkTarget)
		if err != nil {
			return err
		}
		header.Name = relPath

		if err := tarWriter.WriteHeader(header); err != nil {
			return err
		}

		if info.IsDir() || linkTarget != "" {
			return nil
		}

		file, err := os.Open(path)
		if err != nil {
			return err
		}
		defer file.Close()

		_, err = io.Copy(tarWriter, file)
		return err
	})
}

// listBackups returns every backup in bDir matching prefix/suffix, oldest first.
// Timestamped names sort chronologically.
func listBackups(bDir, prefix, suffix string) []string {
	entries, err := os.ReadDir(bDir)
	if err != nil {
		return nil
	}

	var backups []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), prefix) && strings.HasSuffix(e.Name(), suffix) {
			backups = append(backups, filepath.Join(bDir, e.Name()))
		}
	}

	sort.Strings(backups)
	return backups
}

func findLatestBackup(bDir string) string {
	backups := listBackups(bDir, dirBackupPrefix, dirBackupSuffix)
	if len(backups) == 0 {
		return ""
	}
	return backups[len(backups)-1]
}

func isIdentical(sourceDir, backupPath string) bool {
	// Extract backup to temp dir and compare contents.
	// For simplicity, compare SHA256 of all files concatenated.
	sourceHash := hashDir(sourceDir)

	tmpDir, err := os.MkdirTemp("", "drup-backup-check-*")
	if err != nil {
		return false
	}
	defer os.RemoveAll(tmpDir)

	if err := extractTarGz(backupPath, tmpDir); err != nil {
		return false
	}

	backupHash := hashDir(tmpDir)
	return sourceHash == backupHash
}

func hashDir(dir string) string {
	h := sha256.New()
	filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		h.Write(data)
		return nil
	})
	return fmt.Sprintf("%x", h.Sum(nil))
}

func extractTarGz(archivePath, destDir string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()

	gzReader, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gzReader.Close()

	tarReader := tar.NewReader(gzReader)
	for {
		header, err := tarReader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name := filepath.Clean(filepath.FromSlash(header.Name))
		if filepath.IsAbs(name) || name == ".." || strings.HasPrefix(name, ".."+string(filepath.Separator)) {
			return fmt.Errorf("archive path escape: %s", header.Name)
		}
		target := filepath.Join(destDir, name)
		root := filepath.Clean(destDir)
		if target != root && !strings.HasPrefix(target, root+string(filepath.Separator)) {
			return fmt.Errorf("archive path escape: %s", header.Name)
		}
		if header.Typeflag != tar.TypeDir && header.Typeflag != tar.TypeReg && header.Typeflag != tar.TypeSymlink {
			return fmt.Errorf("unsupported archive entry: %s", header.Name)
		}

		switch header.Typeflag {
		case tar.TypeSymlink:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			// Recreate links only when they stay inside the extraction root, so
			// a later entry cannot be written through a link into the system.
			link := filepath.FromSlash(header.Linkname)
			if filepath.IsAbs(link) {
				return fmt.Errorf("archive symlink escape: %s -> %s", header.Name, header.Linkname)
			}
			resolved := filepath.Clean(filepath.Join(filepath.Dir(target), link))
			if resolved != root && !strings.HasPrefix(resolved, root+string(filepath.Separator)) {
				return fmt.Errorf("archive symlink escape: %s -> %s", header.Name, header.Linkname)
			}
			if err := os.Symlink(link, target); err != nil {
				return err
			}
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			outFile, err := os.Create(target)
			if err != nil {
				return err
			}
			if _, err := io.Copy(outFile, tarReader); err != nil {
				outFile.Close()
				return err
			}
			outFile.Close()
		}
	}
	return nil
}

func pruneBackups(bDir, prefix, suffix string, keep int) {
	backups := listBackups(bDir, prefix, suffix)
	if len(backups) <= keep {
		return
	}

	// Delete oldest backups beyond retention limit.
	for _, b := range backups[:len(backups)-keep] {
		os.Remove(b)
	}
}

// resolveFilePath maps a logical file path to an absolute path for the given agent.
