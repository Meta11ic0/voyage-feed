package engine

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"strconv"
)

// ModelVersion 是新建市场使用的模型版本；ModelV1 是历史市场的冻结版本。
const ModelVersion = "random-v2"
const ModelV1 = "random-v1"

// IsSupportedModel 报告市场行的模型版本能否被当前代码接续。
func IsSupportedModel(model string) bool {
	return model == ModelVersion || model == ModelV1
}

func SampleUint(model string, seed uint64, instrumentID string, tick int64, purpose string, retry uint64) uint64 {
	payload := model + "\n" +
		strconv.FormatUint(seed, 10) + "\n" +
		instrumentID + "\n" +
		strconv.FormatInt(tick, 10) + "\n" +
		purpose + "\n" +
		strconv.FormatUint(retry, 10)
	sum := sha256.Sum256([]byte(payload))
	return binary.BigEndian.Uint64(sum[:8])
}

func SampleDigest(model string, seed uint64, instrumentID string, tick int64, purpose string, retry uint64) string {
	payload := model + "\n" +
		strconv.FormatUint(seed, 10) + "\n" +
		instrumentID + "\n" +
		strconv.FormatInt(tick, 10) + "\n" +
		purpose + "\n" +
		strconv.FormatUint(retry, 10)
	sum := sha256.Sum256([]byte(payload))
	return fmt.Sprintf("%x", sum[:])
}

func Uniform(model string, seed uint64, instrumentID string, tick int64, purpose string, n uint64) (uint64, error) {
	if n == 0 {
		return 0, fmt.Errorf("抽样上界必须为正")
	}
	threshold := (uint64(0) - n) % n
	for retry := uint64(0); retry < 100000; retry++ {
		r := SampleUint(model, seed, instrumentID, tick, purpose, retry)
		if r < threshold {
			continue
		}
		return r % n, nil
	}
	return 0, fmt.Errorf("抽样重试次数过多")
}
