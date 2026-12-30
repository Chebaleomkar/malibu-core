package main

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// envRemoveRetired names the retired databases whose files a start removes for
// good. Only the seller database is known on disk once it is retired.
const (
	envRemoveRetired = "MACPROVIDER_GATEWAY_REPLICATION_REMOVE_RETIRED_DATABASES"
	sellerDatabase   = "seller"
)

// resolveRemoveRetired reads envRemoveRetired. A database must be retired
// first, so that one in use can never be named here.
func resolveRemoveRetired(raw string, retired []string) (bool, error) {
	switch strings.TrimSpace(raw) {
	case "":
		return false, nil
	case sellerDatabase:
		if !slices.Contains(retired, sellerDatabase) {
			return false, fmt.Errorf("%s: %q is not in %s", envRemoveRetired, sellerDatabase, envRetireDatabases)
		}
		return true, nil
	}
	return false, fmt.Errorf("%s %q: only %q can be removed", envRemoveRetired, raw, sellerDatabase)
}

// checkRetiredSellerPath refuses a path whose files could belong to a database
// in use. It compares the names as plain strings, not by path component: the
// side files of a database are its name plus a suffix, so a shared beginning
// already means that one database's files could be taken for the other's.
func checkRetiredSellerPath(path string, inUse []string) error {
	if path == "" {
		return errors.New("the seller marketplace is on, or its database has no path")
	}
	if !filepath.IsAbs(path) {
		return fmt.Errorf("the path of the retired seller database must be absolute: %s", path)
	}
	path = filepath.Clean(path)
	info, statErr := os.Stat(path)
	for _, other := range inUse {
		other = filepath.Clean(other)
		if strings.HasPrefix(path, other) || strings.HasPrefix(other, path) {
			return fmt.Errorf("the retired seller database %s overlaps the database %s", path, other)
		}
		if o, err := os.Stat(other); err == nil && statErr == nil && os.SameFile(info, o) {
			return fmt.Errorf("the retired seller database %s is the database %s", path, other)
		}
	}
	return nil
}

// removeRetiredSeller removes the files. A failure must not keep the gateway
// down: the status still lists the files, and the next start tries again.
func removeRetiredSeller(path string) {
	removed, err := wipeDemotedPrimaryDBs([]string{path})
	if err != nil {
		slog.Error("retired seller database not removed; the next start tries again", "path", path, "removed_files", len(removed), "left", *retiredSellerFiles(path), "error", err)
		return
	}
	if len(removed) > 0 {
		slog.Warn("retired seller database removed", "removed_files", len(removed))
	}
}

// retiredSellerFiles names what is left of the retired seller database, for the
// replication status: the gateway may run where nobody can look at its files or
// its log. It also names files that no start removes, such as a backup copy:
// they may hold sellers' data too. nil means that there is no such database here to look for.
func retiredSellerFiles(path string) *[]string {
	if path == "" {
		return nil
	}
	base := filepath.Base(path)
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return &[]string{base} // cannot tell, so do not say that it is gone
	}
	files := []string{}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), base) {
			files = append(files, e.Name())
		}
	}
	return &files
}
