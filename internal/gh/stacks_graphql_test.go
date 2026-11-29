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

	t.Run("HTTP failure is an error", func(t *testing.T) {
		src := batchServer(t, func(batchReq) (int, string) { return http.StatusBadGateway, "bad gateway" })
		if _, err := src.fetchStacks(refsOf("a/x", 7)); err == nil {
			t.Fatal("want an error on 502")
		}
	})
}
