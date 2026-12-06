package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"fadianbao/server/internal/routesign"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	switch os.Args[1] {
	case "keygen":
		runKeygen(os.Args[2:])
	case "sign":
		runSign(os.Args[2:])
	case "verify":
		runVerify(os.Args[2:])
	default:
		printUsage()
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Println("发电报 (FaDianBao) 离线 Ed25519 防封路由签名工具")
	fmt.Println("用法:")
	fmt.Println("  route-signer keygen [--out keys.json]")
	fmt.Println("  route-signer sign --key <private_key_b64|file> --in routes.raw.json --out routes.signed.json")
	fmt.Println("  route-signer verify --pub <public_key_b64> --in routes.signed.json")
}

func runKeygen(args []string) {
	fs := flag.NewFlagSet("keygen", flag.ExitOnError)
	outPath := fs.String("out", "", "可选：输出密钥 JSON 文件路径（权限 0600）")
	_ = fs.Parse(args)

	kp, err := routesign.GenerateKeyPair()
	if err != nil {
		fmt.Fprintf(os.Stderr, "keygen failed: %v\n", err)
		os.Exit(1)
	}
	data, _ := json.MarshalIndent(kp, "", "  ")
	if *outPath != "" {
		if err := os.WriteFile(*outPath, data, 0o600); err != nil {
			fmt.Fprintf(os.Stderr, "write failed: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("已生成密钥对至 %s (请妥善离线保管私钥，严禁提交到公开仓库!)\n", *outPath)
		fmt.Printf("公钥 (写入 client/brand/brand.yaml):\n%s\n", kp.PublicKeyB64)
		return
	}
	fmt.Println(string(data))
}

func runSign(args []string) {
	fs := flag.NewFlagSet("sign", flag.ExitOnError)
	keyArg := fs.String("key", "", "Ed25519 私钥 Base64 或 keygen 生成的 JSON 文件路径")
	inPath := fs.String("in", "", "未签名路由表 JSON 文件路径")
	outPath := fs.String("out", "routes.signed.json", "签名输出文件路径")
	_ = fs.Parse(args)

	if *keyArg == "" || *inPath == "" {
		printUsage()
		os.Exit(1)
	}

	privB64 := strings.TrimSpace(*keyArg)
	if rawKey, err := os.ReadFile(privB64); err == nil {
		var kp routesign.KeyPair
		if json.Unmarshal(rawKey, &kp) == nil && kp.PrivateKeyB64 != "" {
			privB64 = kp.PrivateKeyB64
		} else {
			privB64 = strings.TrimSpace(string(rawKey))
		}
	}

	rawIn, err := os.ReadFile(*inPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "read input failed: %v\n", err)
		os.Exit(1)
	}
	var payload routesign.RoutePayload
	if err := json.Unmarshal(rawIn, &payload); err != nil {
		fmt.Fprintf(os.Stderr, "parse input json failed: %v\n", err)
		os.Exit(1)
	}

	manifest, err := routesign.Sign(payload, privB64)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sign failed: %v\n", err)
		os.Exit(1)
	}
	outBytes, _ := json.MarshalIndent(manifest, "", "  ")
	if err := os.WriteFile(*outPath, outBytes, 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "write output failed: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("签名成功: %s (cluster_id=%s, revision=%d, endpoints=%d)\n",
		*outPath, manifest.Payload.ClusterID, manifest.Payload.Revision, len(manifest.Payload.Endpoints))
}

func runVerify(args []string) {
	fs := flag.NewFlagSet("verify", flag.ExitOnError)
	pubArg := fs.String("pub", "", "Ed25519 公钥 Base64")
	inPath := fs.String("in", "", "已签名路由表 JSON 路径")
	_ = fs.Parse(args)

	if *pubArg == "" || *inPath == "" {
		printUsage()
		os.Exit(1)
	}
	raw, err := os.ReadFile(*inPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "read file failed: %v\n", err)
		os.Exit(1)
	}
	var m routesign.SignedManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		fmt.Fprintf(os.Stderr, "parse signed manifest failed: %v\n", err)
		os.Exit(1)
	}
	p, err := routesign.Verify(&m, strings.TrimSpace(*pubArg), time.Now().UTC())
	if err != nil {
		fmt.Fprintf(os.Stderr, "VERIFY FAILED: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("VERIFY OK: cluster_id=%s revision=%d endpoints=%d expires_at=%s\n",
		p.ClusterID, p.Revision, len(p.Endpoints), p.ExpiresAt)
}
