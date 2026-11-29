package gh

import (
	"net/http"
	"reflect"
	"testing"
)

func TestFetchStacks(t *testing.T) {
	t.Run("maps stack and position, null stays zero, one request", func(t *testing.T) {
		src := serveBody(t, `{"data":{"r0":{
			"pr7":{"stack":{"number":3,"size":2,"baseRefName":"main"},"stackEntry":{"position":2}},
			"pr8":{"stack":null,"stackEntry":null}
		}}}`)
		got, err := src.fetchStacks(refsOf("a/x", 7, 8))
		if err != nil {
			t.Fatalf("fetchStacks: %v", err)
		}
		want := map[PRRef]stackFacts{
			{"a/x", 7}: {Stack: &PRStack{Number: 3, Size: 2, BaseRefName: "main"}, Position: 2},
			{"a/x", 8}: {},
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("got %+v, want %+v", got, want)
		}
		if n := src.rate.requests(); n != 1 {
			t.Errorf("requests = %d, want 1", n)
		}
	})

	t.Run("baseRefName is sanitized like mapPR does", func(t *testing.T) {
		const dirty = "ma\x1b[31min\u009b2J\x07"
		src := serveBody(t, `{"data":{"r0":{
			"pr7":{"stack":{"number":3,"size":2,"baseRefName":"`+`ma\u001b[31min\u009b2J\u0007`+`"},"stackEntry":{"position":2}}
		}}}`)
		got, err := src.fetchStacks(refsOf("a/x", 7))
		if err != nil {
			t.Fatalf("fetchStacks: %v", err)
		}
		want := &PRStack{BaseRefName: dirty}
		sanitize(want)
		if want.BaseRefName == dirty {
			t.Fatal("fixture is not dirty")
		}
		if g := got[PRRef{"a/x", 7}].Stack.BaseRefName; g != want.BaseRefName {
			t.Errorf("BaseRefName = %q, want %q", g, want.BaseRefName)
		}
	})

	t.Run("HTTP failure is an error", func(t *testing.T) {
		src := batchServer(t, func(batchReq) (int, string) { return http.StatusBadGateway, "bad gateway" })
		if _, err := src.fetchStacks(refsOf("a/x", 7)); err == nil {
			t.Fatal("want an error on 502")
		}
	})
}
