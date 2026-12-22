package sandboxpath

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestWriteAttachment(t *testing.T) {
	tests := []struct {
		name        string
		fileName    string
		wantRelPath string
		wantErr     bool
	}{
		{
			name:        "simple filename writes at sandbox root",
			fileName:    "test.txt",
			wantRelPath: "test.txt",
		},
		{
			name:        "relative traversal is reduced to base component",
			fileName:    "../evil.txt",
			wantRelPath: "evil.txt",
		},
		{
			name:        "absolute path is reduced to base component",
			fileName:    "/etc/passwd",
			wantRelPath: "passwd",
		},
		{
			name:        "nested subdirectory path is reduced to base component",
			fileName:    "subdir/test.txt",
			wantRelPath: "test.txt",
		},
		{
			name:     "dot-dot name is rejected",
			fileName: "..",
			wantErr:  true,
		},
		{
			name:     "empty name is rejected",
			fileName: "",
			wantErr:  true,
		},
		{
			name:        "extensionless filename",
			fileName:    "README",
			wantRelPath: "README",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			content := []byte("Test file content")
			relPath, err := WriteAttachment(root, tt.fileName, content)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tt.wantRelPath, relPath)
			got, rerr := os.ReadFile(filepath.Join(root, relPath))
			assert.NoError(t, rerr)
			assert.Equal(t, content, got)
			// Files are written owner-only, like other sandbox artifacts.
			info, serr := os.Stat(filepath.Join(root, relPath))
			assert.NoError(t, serr)
			assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
		})
	}
}

func TestWriteAttachmentCollisionAvoidance(t *testing.T) {
	tests := []struct {
		name     string
		fileName string
		contents []string // written in order; each entry is one upload
		want     []string // expected relative path per upload
	}{
		{
			name:     "second upload of same name gets numeric suffix",
			fileName: "report.md",
			contents: []string{"first", "second"},
			want:     []string{"report.md", "report-1.md"},
		},
		{
			name:     "suffixes increment on repeated collisions",
			fileName: "notes.txt",
			contents: []string{"a", "b", "c"},
			want:     []string{"notes.txt", "notes-1.txt", "notes-2.txt"},
		},
		{
			name:     "extensionless name gets suffix before nothing",
			fileName: "README",
			contents: []string{"x", "y"},
			want:     []string{"README", "README-1"},
		},
		{
			name:     "existing file is never overwritten",
			fileName: "report.md",
			contents: []string{"original", "replacement"},
			want:     []string{"report.md", "report-1.md"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			for i, content := range tt.contents {
				relPath, err := WriteAttachment(root, tt.fileName, []byte(content))
				assert.NoError(t, err)
				assert.Equal(t, tt.want[i], relPath)
			}
			// Every upload must be retrievable with its own content.
			for i, content := range tt.contents {
				got, rerr := os.ReadFile(filepath.Join(root, tt.want[i]))
				assert.NoError(t, rerr)
				assert.Equal(t, content, string(got))
			}
		})
	}
}

func TestWriteAttachmentCollisionCap(t *testing.T) {
	root := t.TempDir()
	// Pre-create the base name and every suffixed variant up to the cap.
	for i := 0; i <= maxAttachmentNameCollisions; i++ {
		name := "report.md"
		if i > 0 {
			name = "report-" + strconv.Itoa(i) + ".md"
		}
		assert.NoError(t, os.WriteFile(filepath.Join(root, name), []byte("old"), 0o600))
	}
	_, err := WriteAttachment(root, "report.md", []byte("new"))
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "too many")
}

// itoa is a tiny strconv.Itoa stand-in to keep the test dependency-light.
func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	digits := ""
	for i > 0 {
		digits = string(rune('0'+i%10)) + digits
		i /= 10
	}
	return digits
}
