package config

import (
	"testing"

	"github.com/computeflux/tee-provider/pkg/crypto"
)

func TestGetMainChainConfig_Local(t *testing.T) {
	cfg := GetMainChainConfig("local")
	if cfg == nil {
		t.Fatal("GetMainChainConfig(local) = nil")
	}
	if cfg.ChainType != "substrate" {
		t.Errorf("ChainType = %q, want substrate", cfg.ChainType)
	}
	if len(cfg.Urls) == 0 || cfg.Urls[0] == "" {
		t.Error("local config should have non-empty Urls")
	}
	if cfg.NetworkLabel != "Local" {
		t.Errorf("NetworkLabel = %q, want Local", cfg.NetworkLabel)
	}
}

func TestGetMainChainConfig_Test(t *testing.T) {
	cfg := GetMainChainConfig("test")
	if cfg == nil {
		t.Fatal("GetMainChainConfig(test) = nil")
	}
	if cfg.ChainType != "substrate" {
		t.Errorf("ChainType = %q, want substrate", cfg.ChainType)
	}
	if cfg.Cipher != crypto.SuiteEd25519 {
		t.Errorf("Cipher = %v, want SuiteEd25519", cfg.Cipher)
	}
	if cfg.NetworkLabel != "Paseo (Asset Hub)" {
		t.Errorf("NetworkLabel = %q", cfg.NetworkLabel)
	}
}

func TestGetMainChainConfig_Main(t *testing.T) {
	cfg := GetMainChainConfig("main")
	if cfg == nil {
		t.Fatal("GetMainChainConfig(main) = nil")
	}
	if cfg.NetworkLabel != "Polkadot (Asset Hub)" {
		t.Errorf("NetworkLabel = %q", cfg.NetworkLabel)
	}
}

func TestGetMainChainConfig_UnknownEnv(t *testing.T) {
	for _, env := range []string{"", "prod", "unknown", "MAIN"} {
		if cfg := GetMainChainConfig(env); cfg != nil {
			t.Errorf("GetMainChainConfig(%q) = %+v, want nil", env, cfg)
		}
	}
}

func TestGetMainChainConfig_ReturnsCopy(t *testing.T) {
	// 修改返回值不应污染全局配置
	cfg := GetMainChainConfig("local")
	cfg.Urls[0] = "wss://hacked.example.com"
	cfg.NetworkLabel = "Hacked"

	again := GetMainChainConfig("local")
	if again.NetworkLabel == "Hacked" {
		t.Error("mutating the returned config polluted the global LocalChainConfig")
	}
	if again.Urls[0] == "wss://hacked.example.com" {
		t.Error("mutating the returned Urls polluted the global LocalChainConfig")
	}
}

func TestGetChainConfigs(t *testing.T) {
	// test：Base Testnet 当前禁用（Token/BLS 地址注释中，见 config/test.go；合约重新部署后恢复）；
	// main：主网合约未部署（地址空）不启用。任何环境都不应返回 nil。
	for _, env := range []string{"local", "test", "main", "unknown"} {
		cfgs := GetChainConfigs(env)
		if cfgs == nil {
			t.Errorf("GetChainConfigs(%q) returned nil, want empty slice", env)
		}
	}
	if cfgs := GetChainConfigs("test"); len(cfgs) != 0 {
		t.Errorf("GetChainConfigs(test) = %+v, want empty (Base Testnet addresses currently disabled)", cfgs)
	}
	if cfgs := GetChainConfigs("main"); len(cfgs) != 0 {
		t.Errorf("GetChainConfigs(main) = %+v, want empty (mainnet contracts not deployed)", cfgs)
	}
}

func TestGetChainConfigs_BaseAddressesHardcoded(t *testing.T) {
	// 环境变量不得影响链配置（防注入）：地址全部写死在 config。
	// 当前 Base Testnet 禁用（地址注释中）：test 环境返回空，且环境变量无法使其出现。
	t.Setenv("BASE_TESTNET_TOKEN_ADDRESS", "0x1111111111111111111111111111111111111111")
	t.Setenv("BASE_TESTNET_BLS_ADDRESS", "0x2222222222222222222222222222222222222222")
	t.Setenv("BASE_TOKEN_ADDRESS", "0x3333333333333333333333333333333333333333")
	t.Setenv("BASE_BLS_ADDRESS", "0x4444444444444444444444444444444444444444")

	cfgs := GetChainConfigs("test")
	if len(cfgs) != 0 {
		t.Fatalf("GetChainConfigs(test) = %+v, want empty (Base Testnet disabled)", cfgs)
	}
	if BaseTestChainConfig.TokenAddress != "" || BaseTestChainConfig.BLSAddress != "" {
		t.Errorf("Base Testnet addresses must stay empty while disabled, got token=%s bls=%s",
			BaseTestChainConfig.TokenAddress, BaseTestChainConfig.BLSAddress)
	}
	if BaseTestChainConfig.Urls[0] != "https://sepolia.base.org" {
		t.Errorf("Base Testnet RPC must be hardcoded, got %s", BaseTestChainConfig.Urls[0])
	}
}
