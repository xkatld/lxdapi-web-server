package console

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sync"
	"time"
)

const (
	TOKEN_TTL                = 10 * time.Minute
	TOKEN_CLEANUP_INTERVAL   = 1 * time.Minute
	MAX_TOTAL_TOKENS         = 256
	MAX_TOKENS_PER_OWNER     = 10
	MAX_TOKENS_PER_CONTAINER = 5
)

var (
	ErrTokenLimitReached         = errors.New("控制台令牌总数已达上限，请稍后再试")
	ErrUserTokenQuotaExceeded    = errors.New("当前用户待使用控制台令牌已达上限")
	ErrContainerTokenQuotaExceed = errors.New("当前容器待使用控制台令牌已达上限")
)

type TokenInfo struct {
	ContainerName string
	Owner         string
	CreatedAt     time.Time
	Used          bool
}

var (
	tokens             = make(map[string]*TokenInfo)
	mu                 sync.Mutex
	token_janitor_once sync.Once
)

func IsTokenQuotaError(err error) bool {
	return errors.Is(err, ErrTokenLimitReached) ||
		errors.Is(err, ErrUserTokenQuotaExceeded) ||
		errors.Is(err, ErrContainerTokenQuotaExceed)
}

func start_token_janitor() {
	token_janitor_once.Do(func() {
		go func() {
			ticker := time.NewTicker(TOKEN_CLEANUP_INTERVAL)
			defer ticker.Stop()
			for range ticker.C {
				mu.Lock()
				prune_expired_tokens_locked(time.Now())
				mu.Unlock()
			}
		}()
	})
}

func prune_expired_tokens_locked(now time.Time) {
	for token, info := range tokens {
		if info.Used || now.Sub(info.CreatedAt) > TOKEN_TTL {
			delete(tokens, token)
		}
	}
}

func GenerateToken(containerName string) (string, error) {
	return GenerateTokenWithOwner("", containerName)
}

func GenerateTokenWithOwner(owner, containerName string) (string, error) {
	if owner == "" {
		owner = "container:" + containerName
	}

	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	token := hex.EncodeToString(raw)

	now := time.Now()
	mu.Lock()
	prune_expired_tokens_locked(now)
	if len(tokens) >= MAX_TOTAL_TOKENS {
		mu.Unlock()
		return "", ErrTokenLimitReached
	}
	owner_count := 0
	container_count := 0
	for _, info := range tokens {
		if info.Owner == owner {
			owner_count++
		}
		if info.ContainerName == containerName {
			container_count++
		}
	}
	if owner_count >= MAX_TOKENS_PER_OWNER {
		mu.Unlock()
		return "", ErrUserTokenQuotaExceeded
	}
	if container_count >= MAX_TOKENS_PER_CONTAINER {
		mu.Unlock()
		return "", ErrContainerTokenQuotaExceed
	}
	tokens[token] = &TokenInfo{
		ContainerName: containerName,
		Owner:         owner,
		CreatedAt:     now,
		Used:          false,
	}
	mu.Unlock()

	start_token_janitor()
	return token, nil
}

func ValidateToken(token string) (string, bool, string) {
	mu.Lock()
	defer mu.Unlock()

	info, exists := tokens[token]
	if !exists {
		return "", false, "令牌无效或已过期"
	}

	if info.Used {
		delete(tokens, token)
		return "", false, "令牌已被使用，无法重复访问"
	}

	if time.Since(info.CreatedAt) > TOKEN_TTL {
		delete(tokens, token)
		return "", false, "令牌已过期（有效期10分钟）"
	}

	return info.ContainerName, true, ""
}

func ValidateAndConsume(token string) (string, bool) {
	info, ok := ValidateAndConsumeInfo(token)
	if !ok {
		return "", false
	}
	return info.ContainerName, true
}

func ValidateAndConsumeInfo(token string) (TokenInfo, bool) {
	mu.Lock()
	defer mu.Unlock()

	info, exists := tokens[token]
	if !exists {
		return TokenInfo{}, false
	}

	if info.Used {
		delete(tokens, token)
		return TokenInfo{}, false
	}

	if time.Since(info.CreatedAt) > TOKEN_TTL {
		delete(tokens, token)
		return TokenInfo{}, false
	}

	delete(tokens, token)
	return *info, true
}
