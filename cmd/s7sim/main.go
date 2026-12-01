// cmd/s7sim 是仅用于开发机/联调的西门子 S7 PLC 模拟器。
//
// DEV-ONLY：默认只监听 127.0.0.1，启动时打印醒目横幅。
// 它按点表生成卷绕字段，并可经控制面注入字节；不能用于生产，
// 也不应该被写进真实 edge_id 的 edge.yaml。
package main

import (
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"github.com/igh-platform/igh-platform/internal/edge/plc/s7sim"
	"github.com/igh-platform/igh-platform/internal/shared/config"
)

func main() {
	var (
		plcFile  = flag.String("plc", "", "PLC 点表文件（configs/devices/instances/*.yaml）")
		edgeDir  = flag.String("edge", "", "或者从边端配置目录加载设备（目录内含 edge.yaml）")
		device   = flag.String("device", "", "设备编码；省略时取第一条")
		listen   = flag.String("listen", "127.0.0.1:1102", "S7 监听地址（默认避开 102 的权限与占用）")
		control  = flag.String("control", "127.0.0.1:1103", "控制 HTTP 监听地址")
		tick     = flag.Duration("tick", 0, "生成层刷新周期，默认 200ms")
		allowWAN = flag.Bool("allow-remote", false, "允许监听非回环地址（仅限受控开发网络）")
	)
	flag.Parse()

	if (*plcFile == "") == (*edgeDir == "") {
		log.Fatal("必须且只能指定 -plc 或 -edge 其中之一")
	}
	if !*allowWAN {
		if !isLoopbackAddr(*listen) {
			log.Fatalf("拒绝监听非回环地址 %s：本进程是开发模拟器，加 -allow-remote 才能覆盖", *listen)
		}
		if !isLoopbackAddr(*control) {
			log.Fatalf("控制面拒绝监听非回环地址 %s：它会改写 PLC 内存", *control)
		}
	}

	devices, err := loadDevices(*plcFile, *edgeDir)
	if err != nil {
		log.Fatalf("加载设备失败: %v", err)
	}
	dev, err := pickDevice(devices, *device)
	if err != nil {
		log.Fatalf("选择设备失败: %v", err)
	}

	fmt.Println("================================================================")
	fmt.Println("  s7sim — S7 PLC SIMULATOR — DEV ONLY")
	fmt.Printf("  设备: %s  主机: %s  端口: %d\n", dev.Code, dev.Host, dev.Port)
	fmt.Printf("  S7 监听:   %s\n", *listen)
	fmt.Printf("  控制面:    %s  (POST /write /tick, GET /snapshot /areas)\n", *control)
	fmt.Println("  仅用于开发/联调；禁止指向生产中心或真实 edge_id。")
	fmt.Println("  写入会跨 tick 保留；覆盖 Doff_No 等生成地址会遮蔽生成值。")
	fmt.Println("================================================================")

	sim, err := s7sim.New(s7sim.Config{Device: dev, TickInterval: *tick})
	if err != nil {
		log.Fatalf("初始化模拟器失败: %v", err)
	}
	defer sim.Close()
	sim.Start()

	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Fatalf("监听 %s 失败: %v", *listen, err)
	}
	defer ln.Close()
	log.Printf("s7sim S7 listening on %s", ln.Addr())

	ctrlLn, err := net.Listen("tcp", *control)
	if err != nil {
		log.Fatalf("控制面监听 %s 失败: %v", *control, err)
	}
	defer ctrlLn.Close()
	srv := &http.Server{Handler: sim.ControlHandler()}
	go func() {
		if err := srv.Serve(ctrlLn); err != nil && err != http.ErrServerClosed {
			log.Printf("control server: %v", err)
		}
	}()
	log.Printf("s7sim control listening on %s", ctrlLn.Addr())

	go func() {
		if err := sim.Serve(ln); err != nil {
			log.Printf("s7 serve: %v", err)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	log.Println("s7sim shutting down")
	_ = srv.Close()
}

func loadDevices(plcFile, edgeDir string) ([]config.PLCDevice, error) {
	if plcFile != "" {
		doc, err := config.LoadPLCInstances(plcFile)
		if err != nil {
			return nil, err
		}
		return doc.Devices, nil
	}
	cfg, err := config.LoadEdge(edgeDir)
	if err != nil {
		return nil, err
	}
	return cfg.Edge.PLC.Devices, nil
}

func pickDevice(devices []config.PLCDevice, code string) (config.PLCDevice, error) {
	if len(devices) == 0 {
		return config.PLCDevice{}, fmt.Errorf("配置里没有设备")
	}
	if code == "" {
		return devices[0], nil
	}
	for _, d := range devices {
		if d.Code == code {
			return d, nil
		}
	}
	return config.PLCDevice{}, fmt.Errorf("找不到设备 %q", code)
}

func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
