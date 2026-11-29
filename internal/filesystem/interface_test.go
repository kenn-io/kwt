package filesystem

import (
	"path/filepath"
	"testing"
)

func TestStandardFileSystem_IsDir(t *testing.T) {
	fs := NewStandardFileSystem()
	tmpDir := t.TempDir()

	testFile := filepath.Join(tmpDir, "test.txt")
	err := fs.WriteFile(testFile, []byte("test"), 0644)
	if err != nil {
		t.Fatalf("Failed to create test file: %v", err)
	}

	tests := []struct {
		name     string
		path     string
		wantDir  bool
		wantFile bool
	}{
		{
			name:     "directory",
			path:     tmpDir,
			wantDir:  true,
			wantFile: false,
		},
		{
			name:     "file",
			path:     testFile,
			wantDir:  false,
			wantFile: true,
		},
		{
			name:     "non-existent",
			path:     filepath.Join(tmpDir, "nonexistent"),
			wantDir:  false,
			wantFile: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isDir := fs.IsDir(tt.path)
			if isDir != tt.wantDir {
				t.Errorf("IsDir() = %v, want %v", isDir, tt.wantDir)
			}

			// Additional check: file should exist if it's either a dir or file
			exists := fs.Exists(tt.path)
			if exists != (tt.wantDir || tt.wantFile) {
				t.Errorf("Exists() = %v, want %v", exists, tt.wantDir || tt.wantFile)
			}
		})
	}
}
