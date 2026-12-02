package sync

import (
	"errors"
	"testing"
)

// 心跳里的上行顺序是业务正确性的一部分：落垛事件按包装单业务编码解析，
// 建单/开始 op 必须在同一批心跳里先生效，否则中心会把垛记成无归属。
// 这条顺序此前只写在一行注释里，没有任何测试守卫。

func TestFlushOnce_OpsBeforeEvents(t *testing.T) {
	var calls []string
	e := &Engine{
		flushOps: func() (int, error) {
			calls = append(calls, "ops")
			return 0, nil
		},
		flushEvents: func() int {
			calls = append(calls, "events")
			return 3
		},
	}

	e.flushOnce()

	if len(calls) != 2 || calls[0] != "ops" || calls[1] != "events" {
		t.Fatalf("上行顺序错误：want [ops events], got %v", calls)
	}
	if e.uploadCount != 3 {
		t.Fatalf("uploadCount 应累加事件条数：want 3, got %d", e.uploadCount)
	}
}

func TestFlushOnce_OpsFailureDoesNotBlockEvents(t *testing.T) {
	eventsCalled := false
	e := &Engine{
		flushOps: func() (int, error) {
			return 0, errors.New("network down")
		},
		flushEvents: func() int {
			eventsCalled = true
			return 2
		},
	}

	e.flushOnce()

	if !eventsCalled {
		t.Fatal("outbox 失败后仍必须上行 PLC 事件：两条通道互不阻断")
	}
	if e.uploadCount != 2 {
		t.Fatalf("uploadCount 应累加事件条数：want 2, got %d", e.uploadCount)
	}
}

func TestFlushOnce_UploadCountAccumulates(t *testing.T) {
	e := &Engine{
		flushEvents: func() int { return 4 },
	}

	e.flushOnce()
	e.flushOnce()

	if e.uploadCount != 8 {
		t.Fatalf("uploadCount 应跨心跳累加：want 8, got %d", e.uploadCount)
	}
}
