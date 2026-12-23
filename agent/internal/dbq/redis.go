package dbq

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ashis05/modulo/contracts"
	"github.com/redis/go-redis/v9"
)

// Redis key convention (the contracts carry keys as plain strings): a key that
// is not valid UTF-8, or that itself starts with "b64:", is written as
// "b64:" + base64(key) in scan results, and the same form is accepted back in
// Key and Keys. Everything else is the key as is.
const b64Prefix = "b64:"

func encodeKey(k string) string {
	if !utf8.ValidString(k) || strings.HasPrefix(k, b64Prefix) {
		return b64Prefix + base64.StdEncoding.EncodeToString([]byte(k))
	}
	return k
}

func decodeKey(k string) (string, bool) {
	if strings.HasPrefix(k, b64Prefix) {
		b, err := base64.StdEncoding.DecodeString(k[len(b64Prefix):])
		return string(b), err == nil
	}
	return k, true
}

const (
	redisCmdDeadline = 3 * time.Second
	redisStringMax   = 65536
	redisPage        = 100
	redisScanTarget  = 100
	redisScanBudget  = 2 * time.Second
	redisScanCalls   = 40
)

func (s *sess) runRedis() {
	in := s.req.Input
	rdb := redis.NewClient(&redis.Options{
		Addr:            net.JoinHostPort(s.req.Host, strconv.Itoa(s.req.Port)),
		Username:        s.req.User,
		Password:        s.req.Password,
		DB:              0,
		Protocol:        2,
		DisableIdentity: true,
		MaxRetries:      -1, // a command is never sent twice
		DialTimeout:     5 * time.Second,
		ReadTimeout:     redisCmdDeadline,
		WriteTimeout:    redisCmdDeadline,
		PoolSize:        2,
	})
	defer rdb.Close()
	s.cancelFn.Store(func() { _ = rdb.Close() })
	var body *contracts.DbResultBody
	var err error
	switch in.Op {
	case contracts.DbOpRedisScan:
		body, err = s.redisScan(rdb)
	case contracts.DbOpRedisKey:
		body, err = s.redisKey(rdb)
	case contracts.DbOpRedisDel:
		body, err = s.redisDel(rdb)
	case contracts.DbOpRedisExpire:
		body, err = s.redisExpire(rdb)
	default:
		s.fatal(contracts.DbErrBadRequest, "unknown operation")
		return
	}
	if err != nil {
		var ue userErr
		if errors.As(err, &ue) {
			s.fatal(ue.code, ue.msg)
			return
		}
		code, e := redisErr(err)
		if c := s.aborted(); c != "" {
			code, e = c, &contracts.DbError{Message: "stopped: " + c}
		}
		s.o.final(contracts.DbqLine{T: "err", Code: code, Error: e, MS: s.ms()})
		return
	}
	s.o.final(contracts.DbqLine{T: "foot", Body: body, MS: s.ms()})
}

func redisErr(err error) (string, *contracts.DbError) {
	msg := err.Error()
	switch {
	case strings.HasPrefix(msg, "NOPERM"):
		return contracts.DbErrForbidden, &contracts.DbError{Message: msg}
	case strings.HasPrefix(msg, "WRONGPASS"), strings.HasPrefix(msg, "NOAUTH"), strings.HasPrefix(msg, "ERR AUTH"):
		return contracts.DbErrUnreachable, &contracts.DbError{Message: "could not log in to Redis"}
	case errors.Is(err, context.DeadlineExceeded):
		return contracts.DbErrTimeout, &contracts.DbError{Message: "the command timed out"}
	}
	var re redis.Error
	if errors.As(err, &re) {
		return CodeRedisError, &contracts.DbError{Message: msg}
	}
	return contracts.DbErrUnreachable, &contracts.DbError{Message: "lost the connection to Redis"}
}

func cmdCtx(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(parent, redisCmdDeadline)
}

func (s *sess) redisScan(rdb *redis.Client) (*contracts.DbResultBody, error) {
	in := s.req.Input
	if len(in.Pattern) > contracts.DbMaxPatternBytes {
		return nil, userErr{contracts.DbErrBadRequest, "pattern too long"}
	}
	switch in.Type {
	case "", "string", "list", "set", "zset", "hash", "stream":
	default:
		return nil, userErr{contracts.DbErrBadRequest, "unknown key type"}
	}
	cursor := uint64(0)
	if in.Cursor != "" {
		c, err := strconv.ParseUint(in.Cursor, 10, 64)
		if err != nil {
			return nil, userErr{contracts.DbErrBadRequest, "bad cursor"}
		}
		cursor = c
	}
	count := int64(in.Count)
	if count < 100 || count > 1000 {
		count = 500
	}
	match := in.Pattern
	if match == "*" {
		match = ""
	}
	t0 := time.Now()
	var keys []string
	scanned := 0
	for calls := 0; calls < redisScanCalls && len(keys) < redisScanTarget && time.Since(t0) < redisScanBudget; calls++ {
		ctx, cancel := cmdCtx(context.Background())
		var page []string
		var next uint64
		var err error
		if in.Type != "" {
			page, next, err = rdb.ScanType(ctx, cursor, match, count, in.Type).Result()
		} else {
			page, next, err = rdb.Scan(ctx, cursor, match, count).Result()
		}
		cancel()
		if err != nil {
			return nil, err
		}
		scanned += int(count)
		keys = append(keys, page...)
		cursor = next
		if cursor == 0 {
			break
		}
	}
	body := &contracts.DbResultBody{Cursor: strconv.FormatUint(cursor, 10), MS: s.ms()}
	sc := int64(scanned)
	body.Size = &sc
	// Type and TTL for the page, pipelined. Items[i] describes Keys[i]: Value.V is
	// the type, Score is the TTL in milliseconds (absent when the key never expires).
	ctx, cancel := cmdCtx(context.Background())
	defer cancel()
	pipe := rdb.Pipeline()
	types := make([]*redis.StatusCmd, len(keys))
	ttls := make([]*redis.DurationCmd, len(keys))
	for i, k := range keys {
		types[i] = pipe.Type(ctx, k)
		ttls[i] = pipe.PTTL(ctx, k)
	}
	if len(keys) > 0 {
		if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
			return nil, err
		}
	}
	used := 0
	for i, k := range keys {
		ek := encodeKey(k)
		used += len(ek) + 80
		if used > resultBudget {
			body.Truncated = true
			break
		}
		body.Keys = append(body.Keys, ek)
		typ := types[i].Val()
		v := typ
		it := contracts.DbRedisItem{Field: &ek, Value: contracts.DbCell{V: &v}}
		if d := ttls[i].Val(); d > 0 {
			ms := float64(d / time.Millisecond)
			it.Score = &ms
		}
		body.Items = append(body.Items, it)
	}
	return body, nil
}

func (s *sess) redisKey(rdb *redis.Client) (*contracts.DbResultBody, error) {
	in := s.req.Input
	key, ok := decodeKey(in.Key)
	if !ok || key == "" {
		return nil, userErr{contracts.DbErrBadRequest, "bad key"}
	}
	ctx, cancel := cmdCtx(context.Background())
	typ, err := rdb.Type(ctx, key).Result()
	cancel()
	if err != nil {
		return nil, err
	}
	body := &contracts.DbResultBody{Type: typ, MS: s.ms()}
	if typ == "none" {
		return body, nil
	}
	ctx, cancel = cmdCtx(context.Background())
	defer cancel()
	if d, err := rdb.PTTL(ctx, key).Result(); err == nil {
		ms := int64(d / time.Millisecond)
		if d < 0 {
			ms = int64(d) // go-redis keeps -1 (no expiry) and -2 (no key) as is
		}
		body.TTL = &ms
	}
	setSize := func(n int64, err error) error {
		if err == nil {
			body.Size = &n
		}
		return err
	}
	cur := uint64(0)
	off := int64(0)
	if in.Cursor != "" {
		n, err := strconv.ParseUint(in.Cursor, 10, 64)
		if err != nil && typ != "stream" {
			return nil, userErr{contracts.DbErrBadRequest, "bad cursor"}
		}
		cur, off = n, int64(n)
	}
	switch typ {
	case "string":
		if err := setSize(rdb.StrLen(ctx, key).Result()); err != nil {
			return nil, err
		}
		v, err := rdb.GetRange(ctx, key, 0, redisStringMax-1).Result()
		if err != nil {
			return nil, err
		}
		c := bigCell([]byte(v), redisStringMax)
		c.T = c.T || *body.Size > redisStringMax
		body.Value = &c
	case "hash":
		if err := setSize(rdb.HLen(ctx, key).Result()); err != nil {
			return nil, err
		}
		kv, next, err := rdb.HScan(ctx, key, cur, "", redisPage).Result()
		if err != nil {
			return nil, err
		}
		for i := 0; i+1 < len(kv); i += 2 {
			f := encodeKey(kv[i])
			body.Items = append(body.Items, contracts.DbRedisItem{Field: &f, Value: cell([]byte(kv[i+1]))})
		}
		body.Cursor = strconv.FormatUint(next, 10)
	case "set":
		if err := setSize(rdb.SCard(ctx, key).Result()); err != nil {
			return nil, err
		}
		ms, next, err := rdb.SScan(ctx, key, cur, "", redisPage).Result()
		if err != nil {
			return nil, err
		}
		for _, m := range ms {
			body.Items = append(body.Items, contracts.DbRedisItem{Value: cell([]byte(m))})
		}
		body.Cursor = strconv.FormatUint(next, 10)
	case "list":
		if err := setSize(rdb.LLen(ctx, key).Result()); err != nil {
			return nil, err
		}
		vs, err := rdb.LRange(ctx, key, off, off+redisPage-1).Result()
		if err != nil {
			return nil, err
		}
		for _, v := range vs {
			body.Items = append(body.Items, contracts.DbRedisItem{Value: cell([]byte(v))})
		}
		body.Cursor = pageCursor(off, len(vs), *body.Size)
	case "zset":
		if err := setSize(rdb.ZCard(ctx, key).Result()); err != nil {
			return nil, err
		}
		zs, err := rdb.ZRangeWithScores(ctx, key, off, off+redisPage-1).Result()
		if err != nil {
			return nil, err
		}
		for _, z := range zs {
			sc := z.Score
			m, _ := z.Member.(string)
			body.Items = append(body.Items, contracts.DbRedisItem{Value: cell([]byte(m)), Score: &sc})
		}
		body.Cursor = pageCursor(off, len(zs), *body.Size)
	case "stream":
		if err := setSize(rdb.XLen(ctx, key).Result()); err != nil {
			return nil, err
		}
		start := "-"
		if in.Cursor != "" && in.Cursor != "0" {
			start = "(" + in.Cursor
		}
		msgs, err := rdb.XRangeN(ctx, key, start, "+", 50).Result()
		if err != nil {
			return nil, err
		}
		for _, m := range msgs {
			id := m.ID
			b, _ := json.Marshal(m.Values)
			body.Items = append(body.Items, contracts.DbRedisItem{Field: &id, Value: cell(b)})
		}
		if len(msgs) == 50 {
			body.Cursor = msgs[len(msgs)-1].ID
		} else {
			body.Cursor = "0"
		}
	default:
		return nil, userErr{contracts.DbErrBadRequest, "unsupported key type"}
	}
	return body, nil
}

func pageCursor(off int64, got int, size int64) string {
	if off+int64(got) >= size || got == 0 {
		return "0"
	}
	return strconv.FormatInt(off+int64(got), 10)
}

// bigCell is cell() with a larger cut, for the one value a key view shows whole.
func bigCell(b []byte, max int) contracts.DbCell {
	if len(b) <= max {
		c := cell(b[:min(len(b), contracts.DbCellMaxBytes)])
		if len(b) > contracts.DbCellMaxBytes {
			// cell() cut it; rebuild without the cut
			if utf8.Valid(b) {
				s := string(b)
				return contracts.DbCell{V: &s}
			}
			s := base64.StdEncoding.EncodeToString(b)
			return contracts.DbCell{V: &s, B: true}
		}
		return c
	}
	b = b[:max]
	if utf8.Valid(b) {
		s := string(b)
		return contracts.DbCell{V: &s, T: true}
	}
	s := base64.StdEncoding.EncodeToString(b)
	return contracts.DbCell{V: &s, T: true, B: true}
}

func (s *sess) redisDel(rdb *redis.Client) (*contracts.DbResultBody, error) {
	in := s.req.Input
	if len(in.Keys) == 0 || len(in.Keys) > contracts.DbMaxDelKeys {
		return nil, userErr{contracts.DbErrBadRequest, "delete takes 1 to 20 explicit keys"}
	}
	keys := make([]string, len(in.Keys))
	for i, k := range in.Keys {
		d, ok := decodeKey(k)
		if !ok || d == "" {
			return nil, userErr{contracts.DbErrBadRequest, "bad key"}
		}
		keys[i] = d
	}
	ctx, cancel := cmdCtx(context.Background())
	defer cancel()
	n, err := rdb.Del(ctx, keys...).Result()
	if err != nil {
		return nil, err
	}
	return &contracts.DbResultBody{RowCount: &n, Command: "DEL", MS: s.ms()}, nil
}

func (s *sess) redisExpire(rdb *redis.Client) (*contracts.DbResultBody, error) {
	in := s.req.Input
	key, ok := decodeKey(in.Key)
	if !ok || key == "" {
		return nil, userErr{contracts.DbErrBadRequest, "bad key"}
	}
	ctx, cancel := cmdCtx(context.Background())
	defer cancel()
	if in.Seconds == nil {
		ok, err := rdb.Persist(ctx, key).Result()
		if err != nil {
			return nil, err
		}
		n := int64(0)
		if ok {
			n = 1
		}
		return &contracts.DbResultBody{RowCount: &n, Command: "PERSIST", MS: s.ms()}, nil
	}
	// EXPIRE 0 would delete the key; a delete has its own confirmed operation.
	if *in.Seconds < 1 || *in.Seconds > 10*365*24*3600 {
		return nil, userErr{contracts.DbErrBadRequest, "seconds must be 1 or more"}
	}
	ok, err := rdb.Expire(ctx, key, time.Duration(*in.Seconds)*time.Second).Result()
	if err != nil {
		return nil, err
	}
	n := int64(0)
	if ok {
		n = 1
	}
	return &contracts.DbResultBody{RowCount: &n, Command: "EXPIRE", MS: s.ms()}, nil
}
