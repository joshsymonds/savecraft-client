package svcmgr

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Publish the image before atomically replacing the command with a link.
// Both names stay on the same filesystem. Subsequent updater renames change
// the image seen by both systemd and the CLI without writing to PATH.
func installPrivateImage(cfg Config, command, image string) error {
	bin, err := openDirectory(filepath.Dir(command))
	if err != nil {
		return err
	}
	defer closeDirectory(bin)
	name := filepath.Base(command)
	source, err := bin.Lstat(name)
	if err != nil {
		return fmt.Errorf("inspect installed command: %w", err)
	}
	if !source.Mode().IsRegular() {
		return errors.New("expected regular installed command")
	}
	dir := filepath.Base(filepath.Dir(image))
	const privateMode = 0o700
	if err = bin.Mkdir(dir, privateMode); err != nil && !os.IsExist(err) {
		return fmt.Errorf("create image directory: %w", err)
	}
	info, err := bin.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != privateMode || !dedicatedBin(image) {
		return errors.New("expected a private directory dedicated to the service image")
	}
	tmp := ".command-" + rand.Text()
	if err = bin.Symlink(image, tmp); err != nil {
		return fmt.Errorf("stage command link: %w", err)
	}
	//nolint:errcheck // Best effort cleanup of an unpublished link.
	defer bin.Remove(tmp)
	if publishErr := publishPrivateImage(cfg, bin, source, image); publishErr != nil {
		return publishErr
	}
	if checkErr := (removalFile{command, source}).checkRemovalTarget(bin, name); checkErr != nil {
		return checkErr
	}
	if err = bin.Rename(tmp, name); err != nil {
		return fmt.Errorf("publish command link: %w", err)
	}
	return nil
}

func publishPrivateImage(cfg Config, bin *os.Root, source os.FileInfo, image string) error {
	target := filepath.Join(filepath.Base(filepath.Dir(image)), source.Name())
	// Never replace an existing namesake on first installation.
	err := bin.Link(source.Name(), target)
	if err == nil {
		return nil
	}
	if !os.IsExist(err) {
		return fmt.Errorf("link service image: %w", err)
	}
	prior, err := bin.Lstat(target)
	if err != nil || !prior.Mode().IsRegular() {
		return errors.New("unexpected private service image")
	}
	if os.SameFile(source, prior) {
		return nil // Retry after publishing the image but before linking the command.
	}
	if verifyErr := verifyPrivateUnit(cfg, image); verifyErr != nil {
		return verifyErr
	}
	tmp := ".image-" + rand.Text()
	if err = bin.Link(source.Name(), tmp); err != nil {
		return fmt.Errorf("stage service image: %w", err)
	}
	//nolint:errcheck // Best effort cleanup after failed publication.
	defer bin.Remove(tmp)
	if err = bin.Rename(tmp, target); err != nil {
		return fmt.Errorf("publish service image: %w", err)
	}
	return nil
}

// A fresh shell download replaces our link. Require an exact previous
// service registration before refreshing the private image.
func verifyPrivateUnit(cfg Config, image string) error {
	unit := unitFilePath(cfg)
	login := loginUnit(os.Getenv("HOME"), unit)
	for _, path := range []string{unit, login} {
		file, err := inspectFile(path)
		if err != nil {
			return err
		}
		if file.info == nil {
			continue
		}
		match, err := matchesBinaryUnit(cfg, image, file, path != unit)
		if err != nil {
			return err
		}
		if match {
			return nil
		}
		break
	}
	return errors.New("refusing to overwrite an unregistered service image")
}
