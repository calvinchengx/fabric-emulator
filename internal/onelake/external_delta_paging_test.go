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

// pagedTarget serves a listing split across pages, each handing the next page's
// token to the caller as a real S3 or Blob endpoint does, and records the
// token each request carried.
func pagedTarget(t *testing.T, targetType string, pages [][]string, tokens *[]string) *httptest.Server {
	t.Helper()
	param := "continuation-token"
	if targetType != "AmazonS3" {
		param = "marker"
	}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := r.URL.Query().Get(param)
		*tokens = append(*tokens, tok)
		i := 0
		if tok != "" {
			if _, err := fmt.Sscanf(tok, "t%d", &i); err != nil {
				http.Error(w, "bad token", http.StatusBadRequest)
				return
			}
		}
		next := ""
		if i+1 < len(pages) {
			next = fmt.Sprintf("t%d", i+1)
		}
		if targetType == "AmazonS3" {
			var b strings.Builder
			for _, k := range pages[i] {
				fmt.Fprintf(&b, "<Contents><Key>%s</Key></Contents>", k)
			}
			fmt.Fprintf(w, "<ListBucketResult>%s<IsTruncated>%v</IsTruncated><NextContinuationToken>%s</NextContinuationToken></ListBucketResult>", b.String(), next != "", next)
			return
		}
		var b strings.Builder
		for _, k := range pages[i] {
			fmt.Fprintf(&b, "<Blob><Name>%s</Name></Blob>", k)
		}
		fmt.Fprintf(w, "<EnumerationResults><Blobs>%s</Blobs><NextMarker>%s</NextMarker></EnumerationResults>", b.String(), next)
	}))
}

func TestListExternalFollowsEveryPage(t *testing.T) {
	pages := [][]string{{"p/a.csv", "p/b.csv"}, {"p/c.csv"}, {"p/d.csv", "p/e.csv"}}
	want := []string{"p/a.csv", "p/b.csv", "p/c.csv", "p/d.csv", "p/e.csv"}
	for _, targetType := range []string{"AmazonS3", "ADLSGen2"} {
		var tokens []string
		target := pagedTarget(t, targetType, pages, &tokens)
		st := newDeltaTestStore(t)
		cred := `{"credentialType":"Basic","username":"AKIA","password":"secret"}`
		if targetType != "AmazonS3" {
			cred = `{"credentialType":"Anonymous"}`
		}
		conn := &store.Connection{DisplayName: "c", CredentialsJSON: cred}
		if err := st.CreateConnection(conn); err != nil {
			t.Fatal(err)
		}
		sc := &store.Shortcut{Name: "s", TargetType: targetType, TargetLocation: target.URL, ConnectionID: conn.ID}
		got, err := New(st, nil).listExternal(sc, "p/", true)
		target.Close()
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%s: %v %v, want %v", targetType, got, err, want)
		}
		if wantTok := []string{"", "t1", "t2"}; !slices.Equal(tokens, wantTok) {
			t.Errorf("%s: tokens sent %q, want %q", targetType, tokens, wantTok)
		}
	}
}

func TestListExternalRefusesAMarkerItAlreadyFollowed(t *testing.T) {
	// A target answering "more" with the same token forever must not loop.
	for _, targetType := range []string{"AmazonS3", "ADLSGen2"} {
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if targetType == "AmazonS3" {
				_, _ = w.Write([]byte("<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>same</NextContinuationToken></ListBucketResult>"))
				return
			}
			_, _ = w.Write([]byte("<EnumerationResults><Blobs/><NextMarker>same</NextMarker></EnumerationResults>"))
		}))
		st := newDeltaTestStore(t)
		conn := &store.Connection{DisplayName: "c", CredentialsJSON: `{"credentialType":"Basic","username":"AKIA","password":"secret"}`}
		if err := st.CreateConnection(conn); err != nil {
			t.Fatal(err)
		}
		sc := &store.Shortcut{Name: "s", TargetType: targetType, TargetLocation: target.URL, ConnectionID: conn.ID}
		_, err := New(st, nil).listExternal(sc, "p/", true)
		target.Close()
		if err == nil || !strings.Contains(err.Error(), "partial listing") {
			t.Errorf("%s: %v, want a refusal of the partial listing", targetType, err)
		}
	}
}

func TestListExternalStopsAtThePageBound(t *testing.T) {
	n := 0
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		fmt.Fprintf(w, "<EnumerationResults><Blobs/><NextMarker>m%d</NextMarker></EnumerationResults>", n)
	}))
	defer target.Close()
	st := newDeltaTestStore(t)
	conn := &store.Connection{DisplayName: "c", CredentialsJSON: `{"credentialType":"Anonymous"}`}
	if err := st.CreateConnection(conn); err != nil {
		t.Fatal(err)
	}
	sc := &store.Shortcut{Name: "s", TargetType: "ADLSGen2", TargetLocation: target.URL, ConnectionID: conn.ID}
	_, err := New(st, nil).listExternal(sc, "p/", true)
	if err == nil || !strings.Contains(err.Error(), "partial listing") || n != maxListPages {
		t.Errorf("%v after %d pages, want a refusal at %d", err, n, maxListPages)
	}
}
