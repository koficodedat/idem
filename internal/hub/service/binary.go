package service

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// tempRoots are the scratch directories of macOS and Linux. A service that points into one breaks when the directory
// is cleaned, and a branch build there would gate its own pushes (plan 12.1).
var tempRoots = []string{"/tmp/", "/private/tmp/", "/var/folders/", "/private/var/folders/", "/var/tmp/"}

// RefuseTemp returns an error when path is in a temp or go-build directory. tmp is the system temp dir.
func RefuseTemp(path, tmp string) error {
	bad := strings.Contains(path, "/go-build")
	for _, root := range tempRoots {
		bad = bad || strings.HasPrefix(path, root)
	}
	if tmp != "" && tmp != "/" {
		bad = bad || strings.HasPrefix(path, strings.TrimSuffix(tmp, "/")+"/")
	}
	if !bad {
		return nil
	}
	return fmt.Errorf("%s is a temporary or go-build binary; the hub must run an installed release. "+
		"Install idem (brew install idem) and run this again, or name a binary with --binary <path>", path)
}

// CheckExecutable returns an error unless path is an absolute path of an executable file.
func CheckExecutable(path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("--binary must be an absolute path, got %q", path)
	}
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("%s is not an executable file", path)
	}
	return nil
}

// StableBinary is the path the service file should name for the running executable exe. A Homebrew binary lives in
// <prefix>/Cellar/idem/<version>/bin and is linked at <prefix>/bin/idem; an upgrade moves the first and keeps the
// second, so the link is the one to name. When there is no such link, or it points at another build, the resolved
// path is used. evalSymlinks is filepath.EvalSymlinks, or a fake.
func StableBinary(exe string, evalSymlinks func(string) (string, error)) (string, error) {
	real, err := evalSymlinks(exe)
	if err != nil {
		return "", err
	}
	// A formula installs under <prefix>/Cellar, a cask (how idem ships) under <prefix>/Caskroom.
	for _, dir := range []string{"/Cellar/", "/Caskroom/"} {
		if i := strings.Index(real, dir); i > 0 {
			link := real[:i] + "/bin/" + filepath.Base(real)
			if got, err := evalSymlinks(link); err == nil && got == real {
				return link, nil
			}
		}
	}
	return real, nil
}
