// Package breaker 是一个熔断器：依赖连续失败几次以后，一段时间内不再访问它，调用直接失败；
// 冷却时间过后只放一个调用去试探，成功就恢复正常，失败就再等一个冷却时间。
// 它只决定“这次要不要去访问”，访问不了以后怎么办（降级）由调用方决定。
package breaker

import (
	"sync"
	"time"
)

// State 是熔断器状态
type State int

const (
	Closed   State = iota // 关闭：正常访问依赖
	Open                  // 打开：不访问依赖，调用直接失败
	HalfOpen              // 半开：只放一个调用去试探
)

// String 返回状态的名字，用在日志和指标的标签里。
func (s State) String() string {
	switch s {
	case Closed:
		return "closed"
	case Open:
		return "open"
	case HalfOpen:
		return "half_open"
	default:
		return "unknown"
	}
}

// Result 是一次被放行的调用结果
type Result int

const (
	Success Result = iota // 依赖应答了（哪怕应答的是一个错误）
	Failure               // 依赖不可用：连不上、超时、连接断开
	Ignore                // 说明不了依赖的好坏，比如调用方自己取消了
)

// Settings 是熔断器的参数。
type Settings struct {
	Failures int           // 关闭时连续失败几次就打开；小于 1 时按 1
	Cooldown time.Duration // 打开以后多久放一个调用去试探
	// OnChange 在状态变化时调用，可以为 nil。它在熔断器的锁里执行（几次变化的先后才不会乱），
	// 所以要快，也不能再调用这个熔断器。
	OnChange func(from, to State)
}

// Breaker 是熔断器，可以被多个 goroutine 同时使用
type Breaker struct {
	settings Settings

	mu         sync.Mutex
	state      State
	generation uint64    // 每次状态变化加一：上一轮放行的调用，结果回来时不再算数
	failures   int       // 关闭时连续失败的次数
	openedAt   time.Time // 最近一次打开的时间
	probing    bool      // 半开时，试探的调用还没回来
	rejected   uint64    // 一共被拒绝了多少次
}

// New 创建一个关闭状态的熔断器。
func New(s Settings) *Breaker {
	if s.Failures < 1 {
		s.Failures = 1
	}
	return &Breaker{settings: s}
}

// Allow 决定这次调用能不能去访问依赖。ok 为 false 时不要访问，直接按失败处理；ok 为 true 时，
// 调用结束后必须用 done 报告一次结果。
func (b *Breaker) Allow() (done func(Result), ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state == Open {
		if time.Since(b.openedAt) < b.settings.Cooldown {
			b.rejected++
			return nil, false
		}
		b.setState(HalfOpen) // 冷却时间到了：这一次调用是试探
	}
	if b.state == HalfOpen {
		if b.probing {
			b.rejected++ // 已经有一个试探在路上，其他调用等它的结果
			return nil, false
		}
		b.probing = true
	}
	generation := b.generation
	return func(r Result) { b.done(generation, r) }, true
}

// done 记下一次调用的结果。generation 是放行时的轮次：状态已经变过的话，这个结果属于上一轮，不算数。
func (b *Breaker) done(generation uint64, r Result) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if generation != b.generation {
		return
	}
	switch b.state {
	case Closed:
		switch r {
		case Success:
			b.failures = 0
		case Failure:
			b.failures++
			if b.failures >= b.settings.Failures {
				b.open()
			}
		}
	case HalfOpen:
		b.probing = false
		switch r {
		case Success:
			b.setState(Closed)
		case Failure:
			b.open()
		}
		// Ignore：这次试探没有结论，状态不变，下一次调用接着试探
	}
}

// open 打开熔断器，从现在开始算冷却时间。
func (b *Breaker) open() {
	b.openedAt = time.Now()
	b.setState(Open)
}

// setState 换到新状态，开始新的一轮：清掉计数，上一轮的结果不再算数。
func (b *Breaker) setState(to State) {
	from := b.state
	b.state = to
	b.generation++
	b.failures = 0
	b.probing = false
	if b.settings.OnChange != nil {
		b.settings.OnChange(from, to)
	}
}

// State 返回现在的状态。打开以后即使冷却时间已过，也要等下一次调用来试探才变成半开。
func (b *Breaker) State() State {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state
}

// Rejected 返回一共拒绝了多少次调用。
func (b *Breaker) Rejected() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.rejected
}
