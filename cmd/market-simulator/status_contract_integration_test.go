//go:build integration

package main

import (
	"context"
	"testing"
	"time"
)

// 契约测试：验收器读 /status 的那几处（smokeWatermark、state）读的是真实处理器的输出。
// 接在已经起好服务的集成用例里调用，运行态与暂停态各调一次。
func assertStatusReadByVerifier(t *testing.T, base, market, wantState string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	body, err := getJSON(ctx, base+"/v1/markets/"+market+"/status")
	if err != nil {
		t.Fatal(err)
	}
	if tick, seq, ok := smokeWatermark(body); !ok || tick <= 0 || seq <= 0 {
		t.Fatalf("验收器读不出逻辑步与最后序号：%d、%d、%v", tick, seq, ok)
	}
	if state := asString(body["state"]); state != wantState {
		t.Fatalf("state 读成 %q，应为 %s", state, wantState)
	}
	for _, key := range []string{"market_id", "dataset_id", "model_version", "market_date", "event_time", "server_time", "logical_tick", "last_event_seq", "first_retained_seq", "state"} {
		if _, found := body[key]; !found {
			t.Fatalf("/status 缺字段 %s：%v", key, body)
		}
	}
}
