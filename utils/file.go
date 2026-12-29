package utils

import (
	"os"
	"path/filepath"
)

func GetOrCreateSpoolDir() (string, error) {
	// prefer the user's cache dir for spooling (potentially large) files (such as wakatime dump download), since /tmp may be backed by tmpfs (i.e. RAM), see https://github.com/muety/wakapi/issues/1030
	// fall back to the default temp dir if no user cache dir can be determined (e.g. $HOME not set for headless / system service users)
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		return os.TempDir(), nil
	}

	// ~/.cache/wakapi on Linux, ~/Library/Caches/wakapi on macOS, %LocalAppData%\wakapi on Windows
	spoolDir := filepath.Join(cacheDir, "wakapi")
	if err := os.MkdirAll(spoolDir, 0o755); err != nil {
		return "", err
	}
	return spoolDir, nil
}
