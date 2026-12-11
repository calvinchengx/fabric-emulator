package onelake

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/calvinchengx/fabric-emulator/internal/store"
)

// externalFolder loads Files/ext/in from an external shortcut whose target lists
// keys, and answers every read with the path asked for.
func externalFolder(t *testing.T, targetType, listing string, recursive bool) (got []string, refusal string, query string) {
	t.Helper()
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("list-type") || r.URL.Query().Get("comp") == "list" {
			query = r.URL.RawQuery
			_, _ = w.Write([]byte(listing))
			return
		}
		_, _ = w.Write([]byte(r.URL.Path))
	}))
	t.Cleanup(target.Close)
	st := newDeltaTestStore(t)
	creds := `{"credentialType":"Anonymous"}`
	if targetType == "AmazonS3" {
		creds = `{"credentialType":"Basic","username":"AKIA","password":"secret"}`
	}
	conn := &store.Connection{DisplayName: "c", CredentialsJSON: creds}
	if err := st.CreateConnection(conn); err != nil {
		t.Fatal(err)
	}
	ws := &store.Workspace{DisplayName: "w"}
	if err := st.CreateWorkspace(ws, store.Principal{ID: "p", Type: "User"}); err != nil {
		t.Fatal(err)
	}
	lake := &store.Item{WorkspaceID: ws.ID, Type: "Lakehouse", DisplayName: "l"}
	if err := st.CreateItem(lake, nil); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateShortcut(&store.Shortcut{ItemID: lake.ID, Path: "Files", Name: "ext",
		TargetType: targetType, TargetLocation: target.URL, TargetPath: "root", ConnectionID: conn.ID}); err != nil {
		t.Fatal(err)
	}
	files, refusal, err := New(st, nil).LoadFiles(lake.ID, "Files/ext/in", true, recursive, "p",
		func(name string) bool { return strings.HasSuffix(name, ".csv") })
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		got = append(got, f.RelPath+"="+string(f.Content))
	}
	return got, refusal, query
}

func listing(targetType string, keys ...string) string {
	var b strings.Builder
	for _, k := range keys {
		if targetType == "AmazonS3" {
			fmt.Fprintf(&b, "<Contents><Key>%s</Key></Contents>", k)
		} else {
			fmt.Fprintf(&b, "<Blob><Name>%s</Name></Blob>", k)
		}
	}
	if targetType == "AmazonS3" {
		return "<ListBucketResult><IsTruncated>false</IsTruncated>" + b.String() + "</ListBucketResult>"
	}
	return "<EnumerationResults><Blobs>" + b.String() + "</Blobs><NextMarker/></EnumerationResults>"
}

func TestRecursiveLoadFilesWalksAnExternalFolder(t *testing.T) {
	keys := []string{"root/in/b.csv", "root/in/", "root/in/deep/er/a.csv", "root/in/_SUCCESS",
		"root/in/out.csv", "root/in/out.csv/part-0.csv"}
	deep := []string{
		"Files/ext/in/b.csv=/root/in/b.csv",
		"Files/ext/in/deep/er/a.csv=/root/in/deep/er/a.csv",
		// out.csv is a folder the target lists as a blob too, so only its part is read.
		"Files/ext/in/out.csv/part-0.csv=/root/in/out.csv/part-0.csv",
	}
	for _, targetType := range []string{"AmazonS3", "ADLSGen2"} {
		got, refusal, query := externalFolder(t, targetType, listing(targetType, keys...), true)
		if refusal != "" || !slices.Equal(got, deep) {
			t.Errorf("%s recursive: %q %q, want %q", targetType, got, refusal, deep)
		}
		if strings.Contains(query, "delimiter") {
			t.Errorf("%s recursive listing was delimited: %q", targetType, query)
		}
		got, refusal, query = externalFolder(t, targetType, listing(targetType, keys...), false)
		if refusal != "" || !slices.Equal(got, deep[:1]) {
			t.Errorf("%s flat: %q %q, want %q", targetType, got, refusal, deep[:1])
		}
		if want := targetType == "AmazonS3"; strings.Contains(query, "delimiter=%2F") != want {
			t.Errorf("%s flat listing query %q, delimited want %v", targetType, query, want)
		}
	}
}

func TestRecursiveLoadFilesRefusesKeysThatLeaveTheShortcut(t *testing.T) {
	for _, key := range []string{"root/in/../../secret.csv", "root/in/x/./y.csv", "root/in//y.csv"} {
		got, refusal, _ := externalFolder(t, "AmazonS3", listing("AmazonS3", key), true)
		if len(got) != 0 || !strings.Contains(refusal, "not a plain path") {
			t.Errorf("%s: %q %q, want a refusal", key, got, refusal)
		}
	}
}

func TestRecursiveLoadFilesRefusesASecondListingPage(t *testing.T) {
	for targetType, page := range map[string]string{
		"AmazonS3": "<ListBucketResult><IsTruncated>true</IsTruncated></ListBucketResult>",
		"ADLSGen2": "<EnumerationResults><Blobs/><NextMarker>m</NextMarker></EnumerationResults>",
	} {
		got, refusal, _ := externalFolder(t, targetType, page, true)
		if len(got) != 0 || !strings.Contains(refusal, "pagination is not supported") {
			t.Errorf("%s: %q %q, want a refusal naming pagination", targetType, got, refusal)
		}
	}
}
