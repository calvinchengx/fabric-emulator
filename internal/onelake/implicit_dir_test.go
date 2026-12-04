package onelake

import (
	"net/http"
	"testing"

	"github.com/calvinchengx/fabric-emulator/internal/store"
)

// A server-side writer creates files without a row for each folder. The folder
// must still stat as a directory: `fab table schema` and `fab ls` ask that first.
func TestAFolderKnownOnlyByItsFilesStatsAsADirectory(t *testing.T) {
	f := newFixture(t)
	if err := f.st.CreateOneLakePath(&store.OneLakePath{
		WorkspaceID: f.ws.ID, ItemID: f.it.ID,
		RelPath: "Tables/people/_delta_log/0.json", Content: []byte("{}"),
	}, false); err != nil {
		t.Fatal(err)
	}
	base := "/" + f.ws.ID + "/" + f.it.ID
	for _, dir := range []string{"/Tables/people", "/Tables/people/_delta_log"} {
		w := f.do("HEAD", base+dir, f.token, nil)
		if w.Code != http.StatusOK || w.Header().Get("x-ms-resource-type") != "directory" {
			t.Fatalf("HEAD %s = %d %q", dir, w.Code, w.Header().Get("x-ms-resource-type"))
		}
	}
	if w := f.do("HEAD", base+"/Tables/peop", f.token, nil); w.Code != http.StatusNotFound {
		t.Fatalf("a name prefix = %d, want 404", w.Code)
	}
}
