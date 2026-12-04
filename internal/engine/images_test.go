package engine

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

func TestSplitPullRef(t *testing.T) {
	tests := []struct{ ref, name, tag string }{
		{"nginx", "nginx", "latest"},
		{"nginx:1.25", "nginx", "1.25"},
		{"ghcr.io/a/b:v1", "ghcr.io/a/b", "v1"},
		{"localhost:5000/app", "localhost:5000/app", "latest"},
		{"nginx@sha256:abc", "nginx", "sha256:abc"},
		{"reg:5000/app:1.0@sha256:x", "reg:5000/app", "sha256:x"},
	}
	for _, tt := range tests {
		name, tag := splitPullRef(tt.ref)
		if name != tt.name || tag != tt.tag {
			t.Errorf("splitPullRef(%q) = (%q, %q), want (%q, %q)", tt.ref, name, tag, tt.name, tt.tag)
		}
	}
}

func TestImagePullRequest(t *testing.T) {
	var got *http.Request
	c, err := New("http://docker.invalid", rt(func(r *http.Request) (*http.Response, error) {
		got = r
		return resp(200, `{"status":"Pulling"}`+"\n"+`{"status":"Done"}`), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.ImagePull(context.Background(), "ghcr.io/a/b:v1", "QUJD"); err != nil {
		t.Fatal(err)
	}
	if got.Method != "POST" || got.URL.Path != apiPrefix+"/images/create" {
		t.Errorf("request = %s %s", got.Method, got.URL.Path)
	}
	q := got.URL.Query()
	if q.Get("fromImage") != "ghcr.io/a/b" || q.Get("tag") != "v1" {
		t.Errorf("query = %q", got.URL.RawQuery)
	}
	if got.Header.Get("X-Registry-Auth") != "QUJD" {
		t.Errorf("X-Registry-Auth = %q", got.Header.Get("X-Registry-Auth"))
	}

	if err := c.ImagePull(context.Background(), "nginx", ""); err != nil {
		t.Fatal(err)
	}
	if _, ok := got.Header["X-Registry-Auth"]; ok {
		t.Error("X-Registry-Auth set without auth")
	}
	if got.URL.Query().Get("fromImage") != "nginx" || got.URL.Query().Get("tag") != "latest" {
		t.Errorf("query = %q", got.URL.RawQuery)
	}
}

func TestImagePullStreamError(t *testing.T) {
	c, err := New("http://docker.invalid", rt(func(r *http.Request) (*http.Response, error) {
		return resp(200, `{"status":"x"}`+"\n"+`{"errorDetail":{"message":"unauthorized: bad creds"},"error":"unauthorized: bad creds"}`), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	err = c.ImagePull(context.Background(), "a/b", "")
	if err == nil || !strings.Contains(err.Error(), "pull failed: unauthorized: bad creds") {
		t.Fatalf("err = %v", err)
	}
}

func TestImageInspectAndRemove(t *testing.T) {
	var got *http.Request
	c, err := New("http://docker.invalid", rt(func(r *http.Request) (*http.Response, error) {
		got = r
		if r.Method == "GET" {
			return resp(200, `{"Id":"sha256:9","Config":{"Labels":{"a":"b"},"Env":["X=1"]}}`), nil
		}
		return resp(200, `[]`), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	img, err := c.ImageInspect(context.Background(), "web:1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Method != "GET" || got.URL.Path != apiPrefix+"/images/web:1/json" {
		t.Errorf("request = %s %s", got.Method, got.URL.Path)
	}
	if img.ID != "sha256:9" || img.Config.Labels["a"] != "b" || len(img.Config.Env) != 1 || img.Config.Env[0] != "X=1" {
		t.Errorf("image = %+v", img)
	}
	if err := c.ImageRemove(context.Background(), "sha256:9"); err != nil {
		t.Fatal(err)
	}
	if got.Method != "DELETE" || got.URL.Path != apiPrefix+"/images/sha256:9" {
		t.Errorf("request = %s %s", got.Method, got.URL.Path)
	}
	if got.URL.Query().Has("force") || got.URL.RawQuery != "" {
		t.Errorf("query = %q", got.URL.RawQuery)
	}
}

func TestImagePullStreamErrorCapped(t *testing.T) {
	long := "head " + strings.Repeat("m", 2000) + " unauthorized: authentication required"
	c, err := New("http://docker.invalid", rt(func(r *http.Request) (*http.Response, error) {
		return resp(200, `{"error":"`+long+`"}`), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	err = c.ImagePull(context.Background(), "a/b", "")
	if err == nil {
		t.Fatal("err = nil")
	}
	got := err.Error()
	if !strings.HasPrefix(got, "pull failed: head ") || !strings.HasSuffix(got, " unauthorized: authentication required") {
		t.Errorf("err = %q", got)
	}
	if len(got) > len("pull failed: ")+errMsgLimit {
		t.Errorf("err is %d bytes", len(got))
	}
}
