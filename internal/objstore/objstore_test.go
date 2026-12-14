package objstore

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPutAndDelete(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = append(got, r.Method+" "+r.URL.EscapedPath()+" "+r.Header.Get("apikey")+" auth="+r.Header.Get("Authorization")+
			" upsert="+r.Header.Get("x-upsert")+" "+string(body))
		if r.URL.Path == "/storage/v1/object/kb/fail" {
			http.Error(w, "nope", http.StatusForbidden)
		}
	}))
	defer srv.Close()
	b := New(srv.URL+"/", "sb_secret_x", "kb")
	if err := b.Put(context.Background(), "t1/d1/สัญญา a.pdf", "application/pdf", []byte("pdf")); err != nil {
		t.Fatal(err)
	}
	if err := b.Delete(context.Background(), "t1/d1/x.pdf"); err != nil {
		t.Fatal(err)
	}
	if err := b.Put(context.Background(), "fail", "text/plain", nil); err == nil {
		t.Fatal("403 not reported")
	}
	want := []string{
		"POST /storage/v1/object/kb/t1/d1/%E0%B8%AA%E0%B8%B1%E0%B8%8D%E0%B8%8D%E0%B8%B2%20a.pdf sb_secret_x auth= upsert=true pdf",
		`DELETE /storage/v1/object/kb sb_secret_x auth= upsert= {"prefixes":["t1/d1/x.pdf"]}`,
	}
	for i, w := range want {
		if got[i] != w {
			t.Errorf("request %d:\n got %s\nwant %s", i, got[i], w)
		}
	}
	legacy := New(srv.URL, "eyJhbGciOi.x.y", "kb")
	_ = legacy.Delete(context.Background(), "a")
	if got[len(got)-1] != `DELETE /storage/v1/object/kb eyJhbGciOi.x.y auth=Bearer eyJhbGciOi.x.y upsert= {"prefixes":["a"]}` {
		t.Errorf("legacy key: %s", got[len(got)-1])
	}
}
