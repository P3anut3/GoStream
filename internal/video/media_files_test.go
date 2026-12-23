package video

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"image"
	"image/png"
	"maps"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gostream/internal/auth"
	"gostream/internal/database"
	"gostream/internal/objectstore/objecttest"

	"github.com/gin-gonic/gin"
)

func TestMediaFiles(t *testing.T) {
	videoDir, coverDir := filepath.Join(t.TempDir(), "videos"), filepath.Join(t.TempDir(), "covers")
	objects := &fakeObjects{}
	onDisk := func(fileType, name string) (string, bool) {
		dir := map[string]string{"video": videoDir, "cover": coverDir}[fileType]
		data, err := os.ReadFile(filepath.Join(dir, name))
		return string(data), err == nil
	}
	inStorage := func(fileType, name string) (string, bool) {
		content, ok := objects.objects[fileType+"s/"+name]
		return content, ok
	}
	for name, place := range map[string]struct {
		files MediaFiles
		read  func(fileType, name string) (string, bool)
	}{
		"disk":    {DiskFiles{VideoDir: videoDir, CoverDir: coverDir}, onDisk},
		"storage": {ObjectFiles{Objects: objects}, inStorage},
	} {
		t.Run(name, func(t *testing.T) {
			for _, c := range []struct{ fileType, extension, contentType string }{
				{"video", ".mp4", "video/mp4"}, {"cover", ".jpg", "image/jpeg"}, {"cover", ".png", "image/png"},
			} {
				content := "a " + c.fileType + " with " + c.extension
				saved, err := place.files.Save(t.Context(), c.fileType, c.extension, strings.NewReader(content))
				if err != nil || !regexp.MustCompile(`^[0-9a-f]{32}\`+c.extension+"$").MatchString(saved) {
					t.Fatalf("%s: saved as %q, %v", c.extension, saved, err)
				}
				if got, ok := place.read(c.fileType, saved); !ok || got != content {
					t.Fatalf("%s: %q, %v", saved, got, ok)
				}
				if name == "storage" && objects.types[c.fileType+"s/"+saved] != c.contentType {
					t.Errorf("%s is served as %q", saved, objects.types[c.fileType+"s/"+saved])
				}
				// Only a file that is being cleaned up goes, and only a name that we gave.
				upload := Upload{Status: "published", FileType: c.fileType, SavedName: saved}
				if err := place.files.Remove(t.Context(), upload); err == nil {
					t.Error("a published file must stay")
				}
				upload.Status = "deleting"
				for range 2 { // the second time it is gone already
					if err := place.files.Remove(t.Context(), upload); err != nil {
						t.Fatal(err)
					}
				}
				if _, ok := place.read(c.fileType, saved); ok {
					t.Errorf("%s is still there", saved)
				}
			}
			for _, bad := range []Upload{
				{Status: "deleting", FileType: "video", SavedName: "../" + strings.Repeat("a", 32) + ".mp4"},
				{Status: "deleting", FileType: "video", SavedName: "notes.txt"},
				{Status: "deleting", FileType: "cover", SavedName: strings.Repeat("a", 32) + ".mp4"},
				{Status: "deleting", FileType: "chunk", SavedName: strings.Repeat("a", 32) + ".mp4"},
			} {
				if err := place.files.Remove(t.Context(), bad); err == nil {
					t.Errorf("%+v must be refused", bad)
				}
			}
		})
	}
	if objects.counted("delete") != 6 {
		t.Errorf("a refused name must not reach the storage: %v", objects.calls)
	}
	if _, err := (DiskFiles{VideoDir: videoDir, CoverDir: coverDir}).Save(t.Context(), "chunk", ".mp4", strings.NewReader("x")); err == nil {
		t.Error("a type that does not exist must be refused")
	}
	if _, err := (ObjectFiles{Objects: objects}).Save(t.Context(), "video", ".exe", strings.NewReader("x")); err == nil {
		t.Error("an extension that we do not serve must be refused")
	}
	objects.fail = map[string]error{"put": errors.New("connection refused")}
	if saved, err := (ObjectFiles{Objects: objects}).Save(t.Context(), "video", ".mp4", strings.NewReader("x")); err == nil || saved != "" {
		t.Errorf("a storage that is away: %q, %v", saved, err)
	}
}

func TestMediaObject(t *testing.T) {
	stem := strings.Repeat("0f", 16)
	for _, c := range []struct{ fileType, name, key, contentType string }{
		{"video", stem + ".mp4", "videos/" + stem + ".mp4", "video/mp4"},
		{"cover", stem + ".jpg", "covers/" + stem + ".jpg", "image/jpeg"},
		{"cover", stem + ".png", "covers/" + stem + ".png", "image/png"},
	} {
		if key, contentType, err := MediaObject(c.fileType, c.name); err != nil || key != c.key || contentType != c.contentType {
			t.Errorf("%s: %s, %s, %v", c.name, key, contentType, err)
		}
	}
	for _, name := range []string{"", "notes.txt", ".gitkeep", stem + ".png", stem + ".mp4.tmp"} {
		if key, _, err := MediaObject("video", name); err == nil || key != "" {
			t.Errorf("%q: %q, %v", name, key, err)
		}
	}
}

// A plain upload goes to the storage, and leaves nothing there when its record cannot be written.
func TestPlainUploadsIntoTheStorage(t *testing.T) {
	secret := []byte("test-only-secret-key-at-least-32-bytes")
	token, err := auth.GenerateToken(123, "", secret)
	if err != nil {
		t.Fatal(err)
	}
	var picture bytes.Buffer
	if err := png.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	mp4 := append([]byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom"), bytes.Repeat([]byte("video "), 500)...)
	for _, c := range []struct {
		fileType, filename string
		content            []byte
	}{{"video", "a.mp4", mp4}, {"cover", "a.png", picture.Bytes()}} {
		for _, broken := range []string{"", "database", "storage"} {
			t.Run(c.fileType+"_without_"+broken, func(t *testing.T) {
				objects := &fakeObjects{}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				switch broken {
				case "storage":
					objects.fail = map[string]error{"put": errors.New("connection refused")}
				case "database":
					// Whoever uploads may have left by then. The file has to go all the same.
					objects.onCall = func(name string) {
						if name == "put" {
							cancel()
						}
					}
				}
				store := &uploadTestStore{wantType: c.fileType, fail: broken == "database", exists: func(name string) bool {
					_, ok := objects.objects[c.fileType+"s/"+name]
					return ok
				}}
				db := sql.OpenDB(store)
				t.Cleanup(func() { db.Close() })
				dir := t.TempDir()
				handler := &Handler{DB: database.WrapSQL(db), UploadDir: dir, CoverDir: dir, Files: ObjectFiles{Objects: objects}}
				router := gin.New()
				router.POST("/video", auth.JWTAuth(secret, nil), handler.Upload)
				router.POST("/cover", auth.JWTAuth(secret, nil), handler.UploadCover)
				var body bytes.Buffer
				form := multipart.NewWriter(&body)
				part, _ := form.CreateFormFile("file", c.filename)
				part.Write(c.content)
				form.Close()
				request := httptest.NewRequest(http.MethodPost, "/"+c.fileType, &body).WithContext(ctx)
				request.Header.Set("Content-Type", form.FormDataContentType())
				request.Header.Set("Authorization", "Bearer "+token)
				response := httptest.NewRecorder()
				router.ServeHTTP(response, request)
				if broken == "" {
					key := c.fileType + "s/" + store.savedName
					if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "/media/"+key) || objects.objects[key] != string(c.content) || len(objects.objects) != 1 {
						t.Errorf("%d %s, stored under %v", response.Code, response.Body, slices.Collect(maps.Keys(objects.objects)))
					}
				} else if response.Code != http.StatusInternalServerError || strings.Contains(response.Body.String(), "refused") || len(objects.objects) != 0 {
					t.Errorf("%d %s, %d objects left", response.Code, response.Body, len(objects.objects))
				}
				if broken == "storage" && store.calls != 0 {
					t.Error("a file that is not stored must not be recorded")
				}
				if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
					t.Errorf("nothing may be written to the disk: %d files, %v", len(files), err)
				}
			})
		}
	}
}

func TestMediaFilesInARealStorage(t *testing.T) {
	store := objecttest.Open(t)
	files := ObjectFiles{Objects: store}
	content := []byte("a small video")
	saved, err := files.Save(t.Context(), "video", ".mp4", bytes.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	if size, err := store.Size(t.Context(), "videos/"+saved); err != nil || size != int64(len(content)) {
		t.Fatalf("%d, %v", size, err)
	}
	for range 2 {
		if err := files.Remove(t.Context(), Upload{Status: "deleting", FileType: "video", SavedName: saved}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.Size(t.Context(), "videos/"+saved); err == nil {
		t.Fatal("the video is still there")
	}
}
