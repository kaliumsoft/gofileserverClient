package main

import (
	"context"
	"errors"
	"net/http"
	"testing"
)

type deadTransport struct{}

func (deadTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("dial tcp: connection refused")
}

func TestCheckServerUnreachable(t *testing.T) {
	old := davClient
	defer func() { davClient = old }()
	davClient = &http.Client{Transport: deadTransport{}}
	err := checkServer(context.Background(), Account{Username: "u"}, []byte("p"), "https://files.example.org/dav/")
	if !errors.Is(err, errUnreachable) {
		t.Fatalf("want errUnreachable, got %v", err)
	}
}

func TestCheckServerReachable(t *testing.T) {
	old := davClient
	defer func() { davClient = old }()
	davClient = &http.Client{Transport: mockDAV(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "PROPFIND" || r.Header.Get("Depth") != "0" {
			t.Errorf("unexpected probe %s depth %s", r.Method, r.Header.Get("Depth"))
		}
		w.WriteHeader(207)
	})}
	if err := checkServer(context.Background(), Account{Username: "u"}, []byte("p"), "https://files.example.org/dav/"); err != nil {
		t.Fatal(err)
	}
}
