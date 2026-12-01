// Command apikeygen 生成 ERP 对外集成 API 的访问 key。
//
// 设计取舍：
//   - key 用 crypto/rand 生成 32 字节（256 位），base64url 无填充，
//     可直接放在 HTTP 头里，不需要再转义；
//   - 配置里只存 SHA-256 摘要。这是**唯一**会打印明文 key 的地方，
//     打印一次后请立即写入密码管理/交付单，不要留在 shell 历史里。
//   - 不做密钥轮换/吊销的自动落盘：配置文件由现场管理，
//     工具只负责"生成一对可用值"，避免自动改配置带来权限与回滚问题。
package main

import (
	"crypto/rand"
	"encoding/base64"
	"flag"
	"fmt"
	"log"
	"strings"

	"github.com/igh-platform/igh-platform/internal/server/service"
)

func main() {
	name := flag.String("name", "erp", "key 名称（会写进日志，用于识别调用方）")
	scopes := flag.String("scopes", "meta,lots,doffings,bobbins,pallets,trolleys", "逗号分隔的权限范围")
	flag.Parse()

	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		log.Fatalf("生成随机 key 失败: %v", err)
	}
	key := base64.RawURLEncoding.EncodeToString(buf)
	sum := service.HashIntegrationKey(key)

	scopeList := make([]string, 0, 6)
	for _, s := range strings.Split(*scopes, ",") {
		if s = strings.TrimSpace(s); s != "" {
			scopeList = append(scopeList, s)
		}
	}

	fmt.Println("明文 key（只显示这一次，请立即妥善保存）:")
	fmt.Println("  " + key)
	fmt.Println()
	fmt.Println("configs/integration/api.yaml 片段:")
	fmt.Printf("keys:\n  - name: %q\n    key_sha256: %q\n    scopes: [%s]\n    enabled: true\n",
		*name, sum, strings.Join(scopeList, ", "))
}
