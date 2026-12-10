package podsecret

// secret_store.go 的读写测试（从 tee-chain/tee_chain_test.go 迁出）。

import (
	"bytes"
	"testing"

	gsrpc "github.com/centrifuge/go-substrate-rpc-client/v4/types"
	"github.com/computeflux/tee-provider/pkg/model"
	dbstore "github.com/computeflux/tee-provider/pkg/storage"
	"github.com/stretchr/testify/require"
)

func setupTestDB(t *testing.T) *dbstore.DB {
	t.Helper()
	db, err := dbstore.NewDBWithPath(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	return db
}

func writeSecretAt(t *testing.T, namespace, key string, val *model.SecretStore) {
	t.Helper()
	require.NoError(t, dbstore.DBSetProtoMessage(dbstore.SECRET_DB, namespace, key, val))
}

func testH160(prefix byte) gsrpc.H160 {
	b := bytes.Repeat([]byte{prefix}, 20)
	return gsrpc.H160(b)
}

func TestGetSecrets_Valid(t *testing.T) {
	setupTestDB(t)

	user := testH160(0xaa)
	writeSecretAt(t, SecretSpace, user.Hex()+"_1", &model.SecretStore{RawEncScrt: [][]byte{[]byte("s1")}})
	writeSecretAt(t, SecretSpace, user.Hex()+"_2", &model.SecretStore{RawEncScrt: [][]byte{[]byte("s2")}})

	secrets, err := GetSecrets(user, []uint64{1, 2, 3})
	require.NoError(t, err)
	require.Equal(t, [][]byte{[]byte("s1")}, secrets[1].RawEncScrt)
	require.Equal(t, [][]byte{[]byte("s2")}, secrets[2].RawEncScrt)
	require.Nil(t, secrets[3].RawEncScrt) // 请求了但不存在 → 空对象
}

// 格式异常的 key 不应 panic（回归测试：GetDiskKeys 原实现直接取 Split[2] 越界）
func TestGetDiskKeys_MalformedKeyNoPanic(t *testing.T) {
	setupTestDB(t)

	user := testH160(0xbb)
	writeSecretAt(t, DiskSpace, user.Hex()+"_1", &model.SecretStore{RawEncScrt: [][]byte{[]byte("k1")}})
	// 写入格式异常的 key（缺少 index 段）
	writeSecretAt(t, DiskSpace, user.Hex()+"_bad", &model.SecretStore{})

	_, err := GetDiskKeys(user, []uint64{1})
	require.Error(t, err)
}

func TestGetSecrets_MalformedKeyNoPanic(t *testing.T) {
	setupTestDB(t)

	user := testH160(0xcc)
	writeSecretAt(t, SecretSpace, user.Hex()+"_1", &model.SecretStore{})
	writeSecretAt(t, SecretSpace, user.Hex()+"_bad", &model.SecretStore{})

	_, err := GetSecrets(user, []uint64{1})
	require.Error(t, err)
}
