package relay

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"
)

// refusalGuardState 是拒答保护存盘的状态（关停时存、启动时读回，重启和在线升级后暂停、第几次接着算）：
// 暂停中或暂停结束不到 refusalStrikeReset 的调用方（只存暂停，不存计数：计数的时间窗只有 10 分钟），
// 还在拦原样重发的被拒内容。账号的计数不存：账号冷却本来就落库。
type refusalGuardState struct {
	Version int                   `json:"version"`
	Callers []refusalSavedCaller  `json:"callers"`
	Refused []refusalSavedContent `json:"refused,omitempty"`
}

type refusalSavedCaller struct {
	Key   string       `json:"key"` // users、sessions 里的键（见 refusalKeys），按 Pause.Scope 放回
	Pause RefusalPause `json:"pause"`
}

type refusalSavedContent struct {
	Key   string    `json:"key"` // refusalContentKey 的十六进制
	Until time.Time `json:"until"`
}

const refusalStateVersion = 1

// snapshot 返回要存盘的状态。
func (g *refusalGuard) snapshot(now time.Time) refusalGuardState {
	g.mu.Lock()
	defer g.mu.Unlock()
	st := refusalGuardState{Version: refusalStateVersion, Callers: []refusalSavedCaller{}}
	for _, m := range []map[string]*refusalCaller{g.users, g.sessions} {
		for k, c := range m {
			if c.pause.Until.IsZero() || now.Sub(c.pause.Until) >= refusalStrikeReset {
				continue
			}
			st.Callers = append(st.Callers, refusalSavedCaller{Key: k, Pause: c.pause})
		}
	}
	for k, until := range g.refused {
		if now.Before(until) {
			st.Refused = append(st.Refused, refusalSavedContent{Key: hex.EncodeToString(k[:]), Until: until})
		}
	}
	return st
}

// restore 读回 snapshot 的结果，返回读回的调用方个数。过期的跳过；已经在跟踪的保留（读回前就有请求）；
// 跟踪的个数满了不再加。
func (g *refusalGuard) restore(st refusalGuardState, now time.Time) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, s := range st.Callers {
		m := g.users
		switch s.Pause.Scope {
		case RefusalScopeUser:
		case RefusalScopeSession:
			m = g.sessions
		default:
			continue
		}
		if s.Key == "" || s.Pause.Until.IsZero() || now.Sub(s.Pause.Until) >= refusalStrikeReset || m[s.Key] != nil ||
			len(m) >= refusalGuardLimit {
			continue
		}
		m[s.Key] = &refusalCaller{counter: newRefusalCounter(refusalCallerWindow), pause: s.Pause}
		n++
	}
	for _, s := range st.Refused {
		var k [sha256.Size]byte
		raw, err := hex.DecodeString(s.Key)
		if err != nil || len(raw) != len(k) || !now.Before(s.Until) || len(g.refused) >= refusalGuardLimit {
			continue
		}
		copy(k[:], raw)
		g.refused[k] = s.Until
	}
	return n
}

// SaveRefusalGuard 把拒答保护的状态写进 path（先写临时文件再改名，只有本用户可读：含下游用户和 IP），
// 返回写入的调用方个数。关停时调用。
func (r *Relay) SaveRefusalGuard(path string) (int, error) {
	st := r.guard.snapshot(time.Now())
	raw, err := json.Marshal(st)
	if err != nil {
		return 0, err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		os.Remove(tmp)
		return 0, err
	}
	return len(st.Callers), os.Rename(tmp, path)
}

// LoadRefusalGuard 读回 path 里的状态并删掉文件（没正常关停时下次不会读回旧状态，比如之后在管理端解除的暂停），
// 返回读回的调用方个数。文件不存在、拒答保护关着时返回 0、nil（关着时文件照样删掉）。
func (r *Relay) LoadRefusalGuard(path string) (int, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer os.Remove(path)
	if !r.config().policy.RefusalGuard {
		return 0, nil
	}
	var st refusalGuardState
	if err := json.Unmarshal(raw, &st); err != nil {
		return 0, fmt.Errorf("relay: %s 不是拒答保护的状态文件：%w", path, err)
	}
	if st.Version != refusalStateVersion {
		return 0, fmt.Errorf("relay: %s 的版本 %d 不认识", path, st.Version)
	}
	return r.guard.restore(st, time.Now()), nil
}
