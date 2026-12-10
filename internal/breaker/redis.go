package breaker

import (
	"context"
	"errors"

	"github.com/redis/go-redis/v9"
)

// ErrOpen 是熔断器拒绝调用时返回的错误：这一次没有访问 Redis。
var ErrOpen = errors.New("熔断中：这次没有访问 Redis")

// RedisHook 把熔断器装到 go-redis 的客户端上：client.AddHook(breaker.RedisHook{Breaker: b})。
// 每条命令、每个管道（包括 MULTI 事务）先问熔断器，被拒绝就直接返回 ErrOpen，不碰网络。
type RedisHook struct {
	Breaker *Breaker
}

// DialHook 不管建连：建连发生在某条命令里面，那条命令已经问过熔断器了。
func (h RedisHook) DialHook(next redis.DialHook) redis.DialHook {
	return next
}

// ProcessHook 管单条命令。
func (h RedisHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		// 调用方已经不等了（go-redis 不会再访问网络），或者是新连接的初始化命令：不经过熔断器
		if ctx.Err() != nil || connectionSetup(cmd) {
			return next(ctx, cmd)
		}
		done, ok := h.Breaker.Allow()
		if !ok {
			return ErrOpen // go-redis 会把返回的错误记到 cmd 上
		}
		err := next(ctx, cmd)
		done(classify(err))
		return err
	}
}

// ProcessPipelineHook 管管道和 MULTI 事务：整个管道算一次调用。
func (h RedisHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		if ctx.Err() != nil || allConnectionSetup(cmds) {
			return next(ctx, cmds)
		}
		done, ok := h.Breaker.Allow()
		if !ok {
			for _, cmd := range cmds {
				cmd.SetErr(ErrOpen) // 管道里每条命令的错误要自己设
			}
			return ErrOpen
		}
		err := next(ctx, cmds)
		done(classify(err))
		return err
	}
}

// connectionSetup 说明 cmd 是不是新连接的初始化命令（HELLO、AUTH、SELECT、CLIENT）。这些命令嵌套在
// 某条普通命令里面发出（普通命令要从连接池拿连接，池子新建一个），那条命令已经问过熔断器了。如果让
// 它们也来问：半开时那条命令就是试探，初始化命令会被当成第二个试探拒掉，试探永远失败，熔断器再也关不上。
func connectionSetup(cmd redis.Cmder) bool {
	switch cmd.Name() {
	case "hello", "auth", "select", "client":
		return true
	}
	return false
}

// allConnectionSetup 说明管道里是不是全是初始化命令（新连接会用管道一次发几条 CLIENT SETINFO）。
func allConnectionSetup(cmds []redis.Cmder) bool {
	for _, cmd := range cmds {
		if !connectionSetup(cmd) {
			return false
		}
	}
	return len(cmds) > 0
}

// classify 把一次调用的错误归成熔断器的结果。
func classify(err error) Result {
	var reply redis.Error
	switch {
	case err == nil, errors.As(err, &reply):
		// 没出错，或者 Redis 回了一个错误（包括 redis.Nil：没有这个 key）：Redis 活着，能应答
		return Success
	case errors.Is(err, context.Canceled):
		// 调用方自己不等了（比如客户端断开），说明不了 Redis 的好坏
		return Ignore
	default:
		// 连不上、超时、连接断开、连接池等不到连接。context.DeadlineExceeded 也算：调用开始时
		// context 还有时间（Hook 先检查过），是在等 Redis 的时候用完的
		return Failure
	}
}
