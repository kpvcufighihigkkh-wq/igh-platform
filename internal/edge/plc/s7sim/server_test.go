package s7sim

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/igh-platform/igh-platform/internal/edge/plc"
	"github.com/igh-platform/igh-platform/internal/shared/config"
)

// loadWinder 从仓库里已生成的点表取 winder-L01。
func loadWinder(t *testing.T) config.PLCDevice {
	t.Helper()
	path := filepath.Join("..", "..", "..", "..", "configs", "devices", "instances", "spinning_sides.yaml")
	doc, err := config.LoadPLCInstances(path)
	if err != nil {
		t.Fatalf("LoadPLCInstances: %v", err)
	}
	for _, d := range doc.Devices {
		if d.Code == "winder-L01" {
			return d
		}
	}
	t.Fatal("winder-L01 not found")
	return config.PLCDevice{}
}

// patternGen 生成只与绝对偏移有关的字节，便于断言"读出的字节落在点表偏移上"。
// 取值 1..250，避免 0 让"未生成"与"生成值为 0"混淆。
func patternGen(_, size int, _ time.Duration) []byte {
	b := make([]byte, size)
	for i := range b {
		b[i] = byte(1 + (i*31+7)%250)
	}
	return b
}

func startServer(t *testing.T, cfg Config) (*Sim, string, int) {
	t.Helper()
	sim, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		sim.Close()
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() {
		_ = ln.Close()
		_ = sim.Close()
	})
	go func() { _ = sim.Serve(ln) }()
	addr := ln.Addr().(*net.TCPAddr)
	sim.Start()
	return sim, "127.0.0.1", addr.Port
}

func dial(t *testing.T, host string, port int) plc.Protocol {
	t.Helper()
	p, err := plc.NewProtocol("s7", host, port, 0, 1)
	if err != nil {
		t.Fatalf("NewProtocol: %v", err)
	}
	if err := p.Connect(); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	return p
}

// TestProtocol_WriteReadChunkedReconnect 是协议黑盒：
// 用真实的 internal/edge/plc s7 驱动（gos7）连接、写、读、分块读、重连。
func TestProtocol_WriteReadChunkedReconnect(t *testing.T) {
	dev := loadWinder(t)
	sim, host, port := startServer(t, Config{Device: dev, Generate: patternGen})

	p := dial(t, host, port)
	defer p.Disconnect()

	const db, base, n = 555, 100, 64
	payload := make([]byte, n)
	for i := range payload {
		payload[i] = byte(0xA0 + i)
	}
	if err := p.WriteArea(db, base, payload); err != nil {
		t.Fatalf("WriteArea: %v", err)
	}

	got, err := p.ReadArea(db, base, n)
	if err != nil {
		t.Fatalf("ReadArea after write: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("read back mismatch:\n got % x\nwant % x", got, payload)
	}

	// 1000 字节写入会被 gos7 按 PDULength-35=445 拆成 445/445/110 三次请求；
	// 分块边界写错时通常只在第二块开始偏移错位，这里直接整段比对。
	const bigBase, bigLen = 2000, 1000
	big := make([]byte, bigLen)
	for i := range big {
		big[i] = byte(i*7 + 11)
	}
	if err := p.WriteArea(db, bigBase, big); err != nil {
		t.Fatalf("chunked WriteArea 1000: %v", err)
	}
	bigGot, err := p.ReadArea(db, bigBase, bigLen)
	if err != nil {
		t.Fatalf("read chunked write: %v", err)
	}
	if !bytes.Equal(bigGot, big) {
		t.Fatalf("chunked write mismatch at first diff %d", firstDiff(bigGot, big))
	}

	// 整个 poll_group 4752 字节：gos7 会按 PDULength-18=462 拆成 11 次请求。
	full, err := p.ReadArea(db, 0, 4752)
	if err != nil {
		t.Fatalf("chunked ReadArea 4752: %v", err)
	}
	if len(full) != 4752 {
		t.Fatalf("len = %d, want 4752", len(full))
	}
	want := patternGen(0, 4752, 0)
	copy(want[base:base+n], payload)
	copy(want[bigBase:bigBase+bigLen], big)
	if !bytes.Equal(full, want) {
		// 只报告第一处差异，避免刷屏。
		for i := range want {
			if full[i] != want[i] {
				t.Fatalf("chunked read differs at %d: got 0x%02X want 0x%02X", i, full[i], want[i])
			}
		}
	}

	// 从非零 start 读：返回的每个字节必须对应绝对偏移，而不是局部偏移。
	part, err := p.ReadArea(db, 198, 198)
	if err != nil {
		t.Fatalf("ReadArea start=198: %v", err)
	}
	if !bytes.Equal(part, want[198:396]) {
		t.Fatal("read at non-zero start did not map to absolute offsets")
	}

	p.Disconnect()

	// 断开重连后写入层仍在（模拟真实 PLC 下装的值不会因上位机重连而丢失）。
	p2 := dial(t, host, port)
	defer p2.Disconnect()
	again, err := p2.ReadArea(db, base, n)
	if err != nil {
		t.Fatalf("reconnect ReadArea: %v", err)
	}
	if !bytes.Equal(again, payload) {
		t.Fatalf("write did not persist across reconnect:\n got % x", again)
	}
	_ = sim
}

func firstDiff(a, b []byte) int {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			return i
		}
	}
	if len(a) != len(b) {
		return min(len(a), len(b))
	}
	return -1
}

// TestProtocol_RealPointTableOffsets 验证默认生成器按真实点表绝对偏移产出数据。
//
// 这证明模拟器不是在"造一套自己的布局"：读出的 4752 字节与
// configs/devices/instances/spinning_sides.yaml 的字段偏移一一对应。
func TestProtocol_RealPointTableOffsets(t *testing.T) {
	dev := loadWinder(t)
	_, host, port := startServer(t, Config{Device: dev})

	p := dial(t, host, port)
	defer p.Disconnect()

	full, err := p.ReadArea(555, 0, 4752)
	if err != nil {
		t.Fatalf("ReadArea: %v", err)
	}

	// W1 左侧 POSITION_Name 绝对偏移 = 0*198 + 96 + 0 = 96。
	if got := string(bytes.TrimRight(full[96:104], " ")); got != "L-01L" {
		t.Fatalf("W1/left POSITION_Name = %q, want L-01L", got)
	}
	// W1 右侧 = 0*198 + 4 = 4。
	if got := string(bytes.TrimRight(full[4:12], " ")); got != "R-01R" {
		t.Fatalf("W1/right POSITION_Name = %q, want R-01R", got)
	}
	// W2 左侧 Doff_No = 1*198 + 96 + 8 = 302；启动瞬间应为 1。
	if got := int(full[302])<<8 | int(full[303]); got != 1 {
		t.Fatalf("W2/left Doff_No = %d, want 1", got)
	}
	// W1 左侧 CodeNumber 绝对偏移 = 96 + 79 = 175，前缀固定。
	if got := string(full[175:180]); got != "G2091" {
		t.Fatalf("W1/left CodeNumber prefix = %q, want G2091", got)
	}
}

// TestProtocol_OutOfRangeIsErrorNotPanic 验证越界读写在协议层是错误响应。
//
// 每个错误用独立连接：s7.go 在任何协议错误后都会把自己标记为断开，
// 复用同一对象只会测到"not connected"，测不到服务器的错误响应。
func TestProtocol_OutOfRangeIsErrorNotPanic(t *testing.T) {
	dev := loadWinder(t)
	_, host, port := startServer(t, Config{Device: dev, Generate: patternGen})

	p := dial(t, host, port)
	if _, err := p.ReadArea(999, 0, 4); err == nil {
		t.Fatal("read unknown db should fail")
	}
	p.Disconnect()

	p2 := dial(t, host, port)
	if err := p2.WriteArea(555, 4750, []byte{1, 2, 3, 4}); err == nil {
		t.Fatal("write past end should fail")
	}
	p2.Disconnect()

	// 服务器没有崩：新连接仍可读。
	p3 := dial(t, host, port)
	defer p3.Disconnect()
	if _, err := p3.ReadArea(555, 0, 16); err != nil {
		t.Fatalf("server unhealthy after error responses: %v", err)
	}
}

type controlClient struct {
	t   *testing.T
	url string
}

func (c controlClient) do(method, path string, body io.Reader) (int, map[string]any) {
	c.t.Helper()
	req, err := http.NewRequest(method, c.url+path, body)
	if err != nil {
		c.t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestControl_WriteSnapshotTick(t *testing.T) {
	dev := loadWinder(t)
	var calls int64
	gen := func(db, size int, elapsed time.Duration) []byte {
		atomic.AddInt64(&calls, 1)
		return patternGen(db, size, elapsed)
	}
	sim, _, _ := startServer(t, Config{Device: dev, Generate: gen})
	ts := httptest.NewServer(sim.ControlHandler())
	defer ts.Close()
	c := controlClient{t: t, url: ts.URL}

	// 注入 W1 左侧 Doff_No = 42（绝对偏移 104）。
	code, body := c.do(http.MethodPost, "/write", bytes.NewBufferString(`{"db":555,"offset":104,"hex":"002a"}`))
	if code != http.StatusOK {
		t.Fatalf("write status = %d (%v)", code, body)
	}
	code, body = c.do(http.MethodGet, "/snapshot?db=555&offset=104&size=2", nil)
	if code != http.StatusOK || body["hex"] != "002a" {
		t.Fatalf("snapshot = %d %v, want hex 002a", code, body)
	}

	// 同块其它 profile 字段必须仍非零（写入层不能遮蔽生成层）。
	code, body = c.do(http.MethodGet, "/snapshot?db=555&offset=96&size=8", nil)
	if code != http.StatusOK {
		t.Fatalf("snapshot position = %d %v", code, body)
	}
	if body["hex"] == "0000000000000000" {
		t.Fatalf("other fields were shadowed by write: %v", body)
	}

	before := atomic.LoadInt64(&calls)
	code, body = c.do(http.MethodPost, "/tick", nil)
	if code != http.StatusOK {
		t.Fatalf("tick status = %d (%v)", code, body)
	}
	if atomic.LoadInt64(&calls) <= before {
		t.Fatal("tick did not regenerate")
	}
	// 写入层必须跨 tick 保留（PLC 下装值不会因为程序周期刷新而消失）。
	code, body = c.do(http.MethodGet, "/snapshot?db=555&offset=104&size=2", nil)
	if code != http.StatusOK || body["hex"] != "002a" {
		t.Fatalf("write lost after tick: %d %v", code, body)
	}

	// 越界 DB / offset 必须是明确错误，而不是 panic。
	code, body = c.do(http.MethodPost, "/write", bytes.NewBufferString(`{"db":999,"offset":0,"hex":"01"}`))
	if code == http.StatusOK || body["error"] == nil {
		t.Fatalf("unknown db should be rejected: %d %v", code, body)
	}
	code, body = c.do(http.MethodPost, "/write", bytes.NewBufferString(`{"db":555,"offset":4751,"hex":"0102"}`))
	if code == http.StatusOK || body["error"] == nil {
		t.Fatalf("out-of-range write should be rejected: %d %v", code, body)
	}
	code, body = c.do(http.MethodGet, "/snapshot?db=555&offset=4752&size=1", nil)
	if code == http.StatusOK || body["error"] == nil {
		t.Fatalf("out-of-range snapshot should be rejected: %d %v", code, body)
	}
	code, body = c.do(http.MethodGet, "/snapshot?db=999", nil)
	if code == http.StatusOK || body["error"] == nil {
		t.Fatalf("unknown db snapshot should be rejected: %d %v", code, body)
	}

	// 边界：负偏移、空数据、接近 MaxInt 的偏移都必须报错且不 panic。
	for _, payload := range []string{
		`{"db":555,"offset":-1,"hex":"01"}`,
		`{"db":555,"offset":0,"data":""}`,
		`{"db":555,"offset":9223372036854775807,"hex":"01"}`,
		`{bad json`,
	} {
		code, body = c.do(http.MethodPost, "/write", bytes.NewBufferString(payload))
		if code == http.StatusOK || body["error"] == nil {
			t.Fatalf("write %s should be rejected: %d %v", payload, code, body)
		}
	}
	code, body = c.do(http.MethodGet, "/snapshot?db=555&offset=-1&size=1", nil)
	if code == http.StatusOK || body["error"] == nil {
		t.Fatalf("negative snapshot offset should be rejected: %d %v", code, body)
	}
}

// TestControl_WriteKeepsProfile 用默认（按点表）生成器验证验收点 3：
// 控制面写一个握手字段后，同 DB 的其它 profile 字段仍然非零，
// 且写入字段跨 tick 保持不变。
func TestControl_WriteKeepsProfile(t *testing.T) {
	dev := loadWinder(t)
	sim, _, _ := startServer(t, Config{Device: dev})
	ts := httptest.NewServer(sim.ControlHandler())
	defer ts.Close()
	c := controlClient{t: t, url: ts.URL}

	if code, body := c.do(http.MethodPost, "/write", bytes.NewBufferString(`{"db":555,"offset":104,"hex":"002a"}`)); code != http.StatusOK {
		t.Fatalf("write: %d %v", code, body)
	}

	// POSITION_Name（96..104）仍是 profile 的 "L-01L"。
	code, body := c.do(http.MethodGet, "/snapshot?db=555&offset=96&size=8", nil)
	if code != http.StatusOK {
		t.Fatalf("snapshot position: %d %v", code, body)
	}
	if body["hex"] != "4c2d30314c202020" { // "L-01L" + 空格补齐
		t.Fatalf("POSITION_Name shadowed by write: %v", body["hex"])
	}
	// CodeNumber（175..187）仍以 G2091 开头。
	code, body = c.do(http.MethodGet, "/snapshot?db=555&offset=175&size=5", nil)
	if code != http.StatusOK || body["hex"] != "4732303931" {
		t.Fatalf("CodeNumber shadowed by write: %d %v", code, body)
	}

	if _, body = c.do(http.MethodPost, "/tick", nil); body["ok"] != true {
		t.Fatalf("tick failed: %v", body)
	}
	code, body = c.do(http.MethodGet, "/snapshot?db=555&offset=104&size=2", nil)
	if code != http.StatusOK || body["hex"] != "002a" {
		t.Fatalf("written field lost across tick: %d %v", code, body)
	}
}

// TestControl_WriteDrivesRealClient 验证控制面写入的字节能被真实 gos7 客户端读到。
func TestControl_WriteDrivesRealClient(t *testing.T) {
	dev := loadWinder(t)
	sim, host, port := startServer(t, Config{Device: dev})
	ts := httptest.NewServer(sim.ControlHandler())
	defer ts.Close()
	c := controlClient{t: t, url: ts.URL}

	// 写 W1 左侧 Doff_No 与 CodeNumber 首字节。
	if code, body := c.do(http.MethodPost, "/write", bytes.NewBufferString(`{"db":555,"offset":104,"hex":"0007"}`)); code != http.StatusOK {
		t.Fatalf("write: %d %v", code, body)
	}

	p := dial(t, host, port)
	defer p.Disconnect()
	got, err := p.ReadArea(555, 104, 2)
	if err != nil {
		t.Fatal(err)
	}
	if got[0] != 0x00 || got[1] != 0x07 {
		t.Fatalf("injected bytes not visible to S7 client: % x", got)
	}
}
