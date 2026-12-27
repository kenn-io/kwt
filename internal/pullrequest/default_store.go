package pullrequest

import (
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/kwt/internal/utils"
)

func DefaultStorePath() string {
	if kwtHome := strings.TrimSpace(os.Getenv("KWT_HOME")); kwtHome != "" {
		if expanded, err := utils.ExpandPath(kwtHome); err == nil {
			return filepath.Join(expanded, "pull-requests.json")
		}
		return filepath.Join(kwtHome, "pull-requests.json")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(".config", "kwt", "pull-requests.json")
	}
	return filepath.Join(home, ".config", "kwt", "pull-requests.json")
}
