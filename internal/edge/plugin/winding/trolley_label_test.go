package winding

import (
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/igh-platform/igh-platform/internal/edge/printer"
	"github.com/igh-platform/igh-platform/internal/shared/config"
	"github.com/igh-platform/igh-platform/internal/shared/model"
)

// capturePrinter 起一个本地 TCP 监听，收集打印机收到的 ZPL。
func capturePrinter(t *testing.T) (*printer.Client, <-chan string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })

	received := make(chan string, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		buf := make([]byte, 4096)
		n, _ := conn.Read(buf)
		received <- string(buf[:n])
	}()

	addr := ln.Addr().(*net.TCPAddr)
	prt := printer.NewClient()
	prt.Register("tpl-trolley", "127.0.0.1", addr.Port)
	if err := prt.RegisterTemplate("trolley",
		"^XA^FDTROLLEY {{.TrolleyNumber}} LOT {{.LotCode}} LINE {{.LineCode}} DOFF {{.DoffCount}} BOBBIN {{.BobbinCount}}^XZ"); err != nil {
		t.Fatalf("register template: %v", err)
	}
	return prt, received
}

// 装车成功后按配置打印丝车标签：车号、批号、产线、落筒数与锭数都要出现在 ZPL 里。
func TestPrintTrolleyLabel_Renders(t *testing.T) {
	db := testDB(t)
	if err := db.AutoMigrate(&model.Trolley{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	var line model.ProductionLine
	if err := db.Where("code = ?", "L01").First(&line).Error; err != nil {
		t.Fatalf("seed line: %v", err)
	}
	var lot model.Lot
	if err := db.Where("code = ?", "G2091200482S").First(&lot).Error; err != nil {
		t.Fatalf("seed lot: %v", err)
	}

	end := time.Now()
	d := model.Doffing{LineID: line.ID, WinderName: "L01/W3/left", DoffNo: 5, LotID: lot.ID, EndTime: &end, BobbinCount: 2}
	if err := db.Create(&d).Error; err != nil {
		t.Fatalf("seed doffing: %v", err)
	}
	for i := 1; i <= 2; i++ {
		if err := db.Create(&model.Bobbin{
			Code: fmt.Sprintf("B-%d", i), DoffingID: d.ID, PlaceInWinder: i,
			LotID: lot.ID, Status: "in_process", CurrentPosition: "trolley",
		}).Error; err != nil {
			t.Fatalf("seed bobbin: %v", err)
		}
	}

	prt, received := capturePrinter(t)
	cfg := &config.EdgeConfig{}
	cfg.Edge.TrolleyLabelPrinter = "tpl-trolley"
	h := &handler{db: db, prt: prt, cfg: cfg}

	trolley := model.Trolley{
		Number: 7, RFID: "R7", LotID: &lot.ID, LineID: &line.ID,
		DoffingIDs: fmt.Sprintf("%d", d.ID), LoadingTime: time.Now(), Status: "loaded",
	}
	h.printTrolleyLabel(trolley)

	select {
	case zpl := <-received:
		for _, want := range []string{"TROLLEY 7", "G2091200482S", "L01", "DOFF 1", "BOBBIN 2"} {
			if !strings.Contains(zpl, want) {
				t.Fatalf("标签缺少 %q：\n%s", want, zpl)
			}
		}
	case <-time.After(2 * time.Second):
		t.Fatal("打印机未收到丝车标签")
	}
}

// 未配置打印机时静默跳过：人工贴标的工位不该因为没配打印机而报错。
func TestPrintTrolleyLabel_NotConfiguredIsNoop(t *testing.T) {
	h := &handler{db: testDB(t), cfg: &config.EdgeConfig{}}
	h.printTrolleyLabel(model.Trolley{Number: 1, LoadingTime: time.Now()})

	h2 := &handler{db: testDB(t)} // cfg 为空
	h2.printTrolleyLabel(model.Trolley{Number: 1, LoadingTime: time.Now()})
}
