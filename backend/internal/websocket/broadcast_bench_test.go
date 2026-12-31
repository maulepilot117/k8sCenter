package websocket

import (
	"fmt"
	"strings"
	"testing"
)

func BenchmarkReviewHub(b *testing.B) {
	for _, n := range []int{1, 25, 100} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			subs := map[*Client]string{}
			for i := 0; i < n; i++ {
				subs[NewClient(nil, nil, nil, nil)] = fmt.Sprint(i)
			}
			h := Hub{subscriptions: map[subKey]map[*Client]string{{Kind: "pods"}: subs}}
			e := ResourceEvent{Kind: "pods", Namespace: "test", EventType: "MODIFIED", Object: map[string]string{"body": strings.Repeat("a", 8192)}}
			for b.Loop() {
				h.broadcastEvent(e)
				for c := range subs {
					c.consumed(<-c.send)
				}
			}
		})
	}
}
