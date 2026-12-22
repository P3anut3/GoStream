package video

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gostream/internal/database"
	"gostream/internal/testutil/mysqltest"
)

// TestListMineReadsOnlyThePage: the author's own list is ordered by the time of publishing, then by id, and MySQL
// finds a page in the index (author_id, created_at) without reading all the author's videos.
func TestListMineReadsOnlyThePage(t *testing.T) {
	test := mysqltest.New(t)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := test.DB.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("INSERT INTO users (id, username, password_hash) VALUES (1, 'list_author', 'x'), (2, 'list_other', 'x')")
	const each = 200
	base := time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC)
	var marks []string
	var args []any
	for i := range 2 * each {
		// Two videos of an author share a second, so the id decides between them.
		marks = append(marks, "(?, ?, ?, '/media/videos/f.mp4', '/cover.svg', ?)")
		args = append(args, i+1, i%2+1, fmt.Sprintf("video %d", i+1), base.Add(time.Duration(i/4)*time.Second))
	}
	exec("INSERT INTO videos (id, author_id, title, play_url, cover_url, created_at) VALUES "+strings.Join(marks, ", "), args...)
	// Author 1's oldest video by id was published last.
	exec("UPDATE videos SET created_at = ? WHERE id = 1", base.Add(time.Hour))
	exec("ANALYZE TABLE videos")

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/me/videos", func(c *gin.Context) { c.Set("userID", uint64(1)) }, (&Handler{DB: database.WrapSQL(test.DB)}).ListMine)
	list := func(page int) []uint64 {
		t.Helper()
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/me/videos?page=%d&page_size=5", page), nil))
		var response struct{ Videos []Video }
		if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil || recorder.Code != http.StatusOK {
			t.Fatalf("status %d, %s", recorder.Code, recorder.Body)
		}
		ids := make([]uint64, len(response.Videos))
		for i, v := range response.Videos {
			ids[i] = v.ID
		}
		return ids
	}
	var first, second []uint64
	read := test.RowsRead(t, func() { first, second = list(1), list(2) })
	if want := []uint64{1, 399, 397, 395, 393}; !reflect.DeepEqual(first, want) {
		t.Errorf("page 1 = %v, want %v", first, want)
	}
	if want := []uint64{391, 389, 387, 385, 383}; !reflect.DeepEqual(second, want) {
		t.Errorf("page 2 = %v, want %v", second, want)
	}
	if read > 40 {
		t.Errorf("two pages of 5 read %d entries: MySQL sorts all %d videos of the author", read, each)
	}
}
