package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"gostream/internal/gateway"
)

// rollout 是一次发布。docker、servers 是它看外面和动外面的全部方式，测试换成假的。
type rollout struct {
	docker  func(ctx context.Context, args ...string) (string, error)
	build   func(ctx context.Context) error                     // nil 表示不构建
	servers func(ctx context.Context) ([]gateway.Server, error) // 网关眼里的实例
	say     func(format string, args ...any)
	compose []string      // docker 后面的公共参数：compose --env-file …
	ready   time.Duration // 新实例最多用多久准备好
	observe time.Duration // 新实例接上请求以后，看多久才停旧的
	maxBad  float64       // 观察期间出错的比例超过这个就撤回

	changed int // 这次换掉、加上或者停掉了几个容器
}

// smokePaths 是新实例接请求之前，直接问它的几个地址：连得上 MySQL 吗、首页的视频查得出来吗、页面在不在。
var smokePaths = []string{"/healthz/mysql", "/feed?limit=1", "/"}

// run 发布新版本，或者退回上一个版本。失败时退回原来的版本，再返回失败的原因。
func (r *rollout) run(ctx context.Context, rollback bool) error {
	service, err := r.service(ctx)
	if err != nil {
		return err
	}
	running, err := r.containers(ctx, "api")
	if err != nil {
		return err
	}
	if len(running) == 0 {
		return errors.New("API 没有在运行，不需要一个一个地换：docker compose --env-file .env.compose up -d --build")
	}
	if _, err := r.servers(ctx); err != nil {
		return err
	}
	// 上次发布中断的话，新旧都有。序号最小的是最早启动的，也就是旧的。
	before := running[0].image
	previousTag, runningTag := siblingTag(service.Image, "previous"), siblingTag(service.Image, "running")
	// 新的 worker 看得懂旧版本写的事件，旧的 worker 不一定看得懂新的，所以往前走先换 worker，往回退最后换。
	forward, backward := []string{"worker", "api"}, []string{"api", "worker"}
	order, older := forward, ""
	if rollback {
		if older, err = r.imageID(ctx, previousTag); err != nil {
			return errors.New("没有上一个版本可以退回（" + previousTag + " 不存在）")
		}
		if older == before {
			return errors.New("现在运行的就是 " + previousTag)
		}
	}
	// 先让正在运行的版本有一个自己的标签。service.Image 这个标签，新镜像一构建好就归新的了；要是旧镜像只有这一个标签，
	// Docker 当场就把它删掉，哪怕还有容器在用它跑（Docker 29 实测；用 docker tag 移走标签倒不会），到时候想退也没得退。
	kept := r.tag(ctx, before, runningTag) == nil
	if !kept && ctx.Err() == nil {
		r.say("注意：正在运行的版本 %s 的镜像已经不在了（多半是先自己构建过），这次发布没有退路", short(before))
	}
	switch {
	case rollback:
		order = backward
		if err := r.tag(ctx, older, service.Image); err != nil {
			return err
		}
	case r.build != nil:
		r.say("构建镜像 %s", service.Image)
		if err := r.build(ctx); err != nil {
			return err
		}
	}
	after, err := r.imageID(ctx, service.Image)
	if err != nil {
		return err
	}
	if after != before {
		r.say("%s：%s → %s", service.Image, short(before), short(after))
	}
	began, start := time.Now(), r.gatewayErrors(ctx)
	err = r.replace(ctx, order, service.Deploy.Replicas)
	if err == nil {
		if after != before {
			// 都换好了才动这两个标签：失败的发布不会把真正能退回去的那个版本弄丢。先 previous，后 running，
			// 旧镜像才不会有一刻没有标签。
			ctx := context.WithoutCancel(ctx)
			if kept {
				err = r.tag(ctx, before, previousTag)
			}
			if err = errors.Join(err, r.tag(ctx, after, runningTag)); err != nil {
				r.say("注意：实例都换好了，但是没能记下上一个版本，-rollback 用不了: %v", err)
			}
		}
		if r.changed == 0 {
			r.say("已经都是 %s，没有要换的", short(after))
			return nil
		}
		r.say("完成：%d 个实例都是 %s，用了 %.0f 秒，期间网关上 %d 个请求出错", service.Deploy.Replicas, short(after), time.Since(began).Seconds(), r.gatewayErrors(ctx)-start)
		return nil
	}
	if ctx.Err() != nil {
		return errors.New("中断了：没换的还是旧版本，都在正常工作；再运行一次会接着做")
	}
	if after == before {
		return fmt.Errorf("发布失败：%w。镜像没变，是 compose.yaml 的改动有问题；没换的实例还是原来的配置", err)
	}
	if !kept {
		return fmt.Errorf("发布失败：%w。原来的镜像不在了，退不回去；没换的实例照常工作，修好以后再发布一次", err)
	}
	// 标签也要指回去，不然下次有人运行 docker compose up，就把有问题的版本带上线了。
	r.say("%v；退回 %s", err, short(before))
	if undo := r.tag(ctx, before, service.Image); undo != nil {
		return fmt.Errorf("发布失败：%w；退回也失败了: %v", err, undo)
	}
	if undo := r.replace(ctx, backward, service.Deploy.Replicas); undo != nil {
		return fmt.Errorf("发布失败：%w；退回也失败了: %v", err, undo)
	}
	return fmt.Errorf("发布失败：%w。已经退回 %s，期间网关上 %d 个请求出错", err, short(before), r.gatewayErrors(ctx)-start)
}

func (r *rollout) replace(ctx context.Context, order []string, replicas int) error {
	for _, service := range order {
		var err error
		if service == "worker" {
			err = r.replaceWorker(ctx)
		} else {
			err = r.replaceAPI(ctx, replicas)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// replaceWorker 直接换掉 worker：它不接请求，停的这一两秒里消息在 RabbitMQ 和 outbox 里等着，不会丢。
func (r *rollout) replaceWorker(ctx context.Context) error {
	want, err := r.wanted(ctx, "worker")
	if err != nil {
		return err
	}
	current, err := r.containers(ctx, "worker")
	if err != nil {
		return err
	}
	if len(current) == 1 && current[0].version == want {
		return nil
	}
	r.say("换 worker")
	r.changed++
	if _, err := r.docker(ctx, r.composeArgs("up", "--detach", "--no-deps", "--no-build", "worker")...); err != nil {
		return err
	}
	// 它没有健康检查。配置不对或者连不上依赖时，它会退出，再被 Docker 重启；3 秒里没有退出过就算好的。
	for range 6 {
		if err := sleep(ctx, 500*time.Millisecond); err != nil {
			return err
		}
		now, err := r.containers(ctx, "worker")
		if err != nil {
			return err
		}
		if len(now) != 1 || now[0].status != "running" || now[0].restarts > 0 {
			r.showLogs(ctx, now)
			return errors.New("新的 worker 启动以后退出了")
		}
	}
	return nil
}

// replaceAPI 把 API 实例一个一个换成现在的镜像和配置，直到不多不少 replicas 个都是新的。
//
// 它每一轮都重新看现在有哪些实例，不靠记着做到第几步，所以中断以后再运行一次就能接着做，退回也是用它。
func (r *rollout) replaceAPI(ctx context.Context, replicas int) error {
	want, err := r.wanted(ctx, "api")
	if err != nil {
		return err
	}
	for {
		all, err := r.containers(ctx, "api")
		if err != nil {
			return err
		}
		old := slices.DeleteFunc(slices.Clone(all), func(c container) bool { return c.version == want })
		switch {
		case len(old) == 0 && len(all) == replicas:
			return nil
		case len(all) <= replicas:
			// 先加一个新的，再停旧的：接请求的实例任何时候都不比平时少。
			if err := r.add(ctx, all, want); err != nil {
				return err
			}
		case len(old) > 0:
			if err := r.retire(ctx, old[0]); err != nil {
				return err
			}
		default:
			if err := r.retire(ctx, all[0]); err != nil {
				return err
			}
		}
	}
}

// add 启动一个 want 这个版本的新实例，确认它没问题才返回。有问题就把它撤掉，原来的实例一个都不受影响。
func (r *rollout) add(ctx context.Context, existing []container, want version) error {
	r.changed++
	if _, err := r.docker(ctx, r.composeArgs("up", "--detach", "--no-deps", "--no-build", "--no-recreate", "--scale", "api="+strconv.Itoa(len(existing)+1), "api")...); err != nil {
		return err
	}
	all, err := r.containers(ctx, "api")
	if err != nil {
		return err
	}
	added := slices.DeleteFunc(all, func(c container) bool {
		return slices.ContainsFunc(existing, func(e container) bool { return e.id == c.id })
	})
	if len(added) != 1 {
		return fmt.Errorf("应该多出 1 个实例，实际多了 %d 个", len(added))
	}
	if added[0].version == want {
		err = r.check(ctx, added[0])
	} else { // 不停下来的话，它会一直被当成旧的，换来换去没有尽头
		err = fmt.Errorf("新实例 %s 不是这次要发布的版本：可能发布的时候又有人构建了镜像，或者改了 compose.yaml", added[0].name)
	}
	if err == nil || ctx.Err() != nil {
		return err
	}
	r.showLogs(ctx, added)
	if retired := r.retire(ctx, added[0]); retired != nil {
		return fmt.Errorf("%w；撤掉它也失败了: %v", err, retired)
	}
	return err
}

// check 一步步确认新实例没问题：自己说准备好了、直接问它几个地址都答得对、网关认它、真实的请求在它身上不出错。
func (r *rollout) check(ctx context.Context, c container) error {
	began := time.Now()
	for c.health != "healthy" {
		if c.status != "running" || c.restarts > 0 || c.health == "unhealthy" {
			return fmt.Errorf("新实例 %s 启动失败", c.name)
		}
		if time.Since(began) > r.ready {
			return fmt.Errorf("新实例 %s 过了 %v 还没准备好", c.name, r.ready)
		}
		if err := sleep(ctx, 300*time.Millisecond); err != nil {
			return err
		}
		now, err := r.inspect(ctx, c.id)
		if err != nil {
			return err
		}
		c = now[0]
	}
	ready := time.Since(began)
	for _, path := range smokePaths {
		status, err := r.docker(ctx, "exec", c.id, "curl", "--silent", "--output", "/dev/null", "--max-time", "5", "--write-out", "%{http_code}", "http://127.0.0.1:8080"+path)
		if err != nil || status != "200" {
			return fmt.Errorf("新实例 %s 的 %s 应该是 200，实际是 %q", c.name, path, status)
		}
	}
	for up := false; !up; {
		if time.Since(began) > r.ready {
			return fmt.Errorf("网关过了 %v 还没有给新实例 %s 请求", r.ready, c.name)
		}
		if err := sleep(ctx, 300*time.Millisecond); err != nil {
			return err
		}
		servers, err := r.servers(ctx)
		if err != nil {
			return err
		}
		own, _ := gateway.Split(servers, c.address)
		up = own.Up()
	}
	r.say("新实例 %s：%.1f 秒后准备好，冒烟测试通过，网关开始给它请求；看 %v", c.name, ready.Seconds(), r.observe)
	return r.watch(ctx, c)
}

// watch 看新实例接真实请求的情况。出错的比例超过 maxBad 就返回错误，不等看完；只有 1 个请求出错时不算，可能是碰巧。
// 旧实例同一段时间的出错比例也报出来：两边都高，多半是数据库这类公用的东西坏了，不是新版本的问题，但也不该在这时候发布。
func (r *rollout) watch(ctx context.Context, c container) error {
	servers, err := r.servers(ctx)
	if err != nil {
		return err
	}
	freshStart, restStart := gateway.Split(servers, c.address)
	for began := time.Now(); ; {
		if err := sleep(ctx, min(time.Second, max(r.observe-time.Since(began), time.Millisecond))); err != nil {
			return err
		}
		servers, err := r.servers(ctx)
		if err != nil {
			return err
		}
		fresh, rest := gateway.Split(servers, c.address)
		if !fresh.Up() {
			return fmt.Errorf("新实例 %s 接上请求以后又不行了（网关看到的状态是 %q）", c.name, fresh.Status)
		}
		fresh, rest = fresh.Since(freshStart), rest.Since(restStart)
		if fresh.Bad >= 2 && float64(fresh.Bad) > r.maxBad*float64(fresh.Total) {
			return fmt.Errorf("新实例 %s 的 %d 个请求里有 %d 个出错（旧实例 %d 个里 %d 个）", c.name, fresh.Total, fresh.Bad, rest.Total, rest.Bad)
		}
		if time.Since(began) >= r.observe {
			r.say("新实例处理了 %d 个请求，%d 个出错；其他实例 %d 个，%d 个出错", fresh.Total, fresh.Bad, rest.Total, rest.Bad)
			return nil
		}
	}
}

// retire 停掉一个实例再删掉它的容器。docker stop 发 SIGTERM，然后最多等 stop_grace_period：实例自己先让网关不再给
// 新请求，再把手上的做完（cmd/server 的 drain）。退出码不是 0，说明没等到做完就被强行停了。
func (r *rollout) retire(ctx context.Context, c container) error {
	r.changed++
	began := time.Now()
	if _, err := r.docker(ctx, "stop", c.id); err != nil {
		return err
	}
	stopped, err := r.inspect(ctx, c.id)
	if err != nil {
		return err
	}
	if _, err := r.docker(ctx, "rm", c.id); err != nil {
		return err
	}
	how := "手上的请求都做完了"
	if stopped[0].exitCode != 0 {
		how = fmt.Sprintf("可能有请求没做完，退出码 %d", stopped[0].exitCode)
	}
	r.say("停掉 %s（%s）：用了 %.1f 秒，%s", c.name, short(c.image), time.Since(began).Seconds(), how)
	return nil
}

// showLogs 显示有问题的容器最后几行日志，看得到它为什么不行。
func (r *rollout) showLogs(ctx context.Context, containers []container) {
	for _, c := range containers {
		if logs, err := r.docker(ctx, "logs", "--tail", "5", c.id); err == nil && logs != "" {
			r.say("%s 的最后几行日志：\n%s", c.name, logs)
		}
	}
}

// service 是 compose.yaml 里 api 的配置，只取用得到的两项。整份配置里有密码，所以只解析，从不显示。
type service struct {
	Image  string `json:"image"`
	Deploy struct {
		Replicas int `json:"replicas"`
	} `json:"deploy"`
}

func (r *rollout) service(ctx context.Context) (service, error) {
	out, err := r.docker(ctx, r.composeArgs("config", "--format", "json")...)
	if err != nil {
		return service{}, err
	}
	var config struct {
		Services map[string]service `json:"services"`
	}
	if err := json.Unmarshal([]byte(out), &config); err != nil {
		return service{}, errors.New("看不懂 docker compose config 的输出")
	}
	api := config.Services["api"]
	if api.Image == "" || api.Deploy.Replicas < 1 {
		return service{}, errors.New("compose.yaml 里的 api 没有镜像或实例数")
	}
	return api, nil
}

// version 是一个容器用的镜像和配置；有一样不同，就要换。
type version struct {
	image string // 镜像 ID
	hash  string // Compose 算出来的配置摘要，compose.yaml 里这个服务改过就会变
}

type container struct {
	version
	id, name string
	number   int    // Compose 给的序号，越大越新
	status   string // running、restarting、exited……
	health   string // starting、healthy、unhealthy；没有健康检查时是空的
	restarts int
	exitCode int
	address  string // 在 Compose 网络里的 IP
}

// inspectFormat 只取用得到的几项：完整的结果里有环境变量，也就有密码。
// 要写 .ID，不能照着 JSON 里的名字写 .Id：那样 docker 会退回去用原始的 JSON 套模板，没有健康检查的容器（worker）
// 缺 Health 这一项，就直接报错。
const inspectFormat = `{{.ID}}|{{.Name}}|{{.Image}}|{{index .Config.Labels "com.docker.compose.config-hash"}}|{{index .Config.Labels "com.docker.compose.container-number"}}|` +
	`{{.State.Status}}|{{if .State.Health}}{{.State.Health.Status}}{{end}}|{{.RestartCount}}|{{.State.ExitCode}}|{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}`

func (r *rollout) inspect(ctx context.Context, ids ...string) ([]container, error) {
	out, err := r.docker(ctx, append([]string{"inspect", "--format", inspectFormat}, ids...)...)
	if err != nil {
		return nil, err
	}
	var containers []container
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(strings.TrimSpace(line), "|")
		if len(f) != 10 {
			return nil, errors.New("看不懂 docker inspect 的输出")
		}
		c := container{id: f[0], name: strings.TrimPrefix(f[1], "/"), version: version{image: f[2], hash: f[3]}, status: f[5], health: f[6], address: f[9]}
		for _, n := range []struct {
			text string
			to   *int
		}{{f[4], &c.number}, {f[7], &c.restarts}, {f[8], &c.exitCode}} {
			if *n.to, err = strconv.Atoi(n.text); err != nil {
				return nil, errors.New("看不懂 docker inspect 的输出")
			}
		}
		containers = append(containers, c)
	}
	return containers, nil
}

// containers 返回一个服务现在的所有容器，旧的在前。
func (r *rollout) containers(ctx context.Context, service string) ([]container, error) {
	ids, err := r.docker(ctx, r.composeArgs("ps", "--all", "--quiet", service)...)
	if err != nil || ids == "" {
		return nil, err
	}
	containers, err := r.inspect(ctx, strings.Fields(ids)...)
	slices.SortFunc(containers, func(a, b container) int { return a.number - b.number })
	return containers, err
}

// wanted 是 service 现在应该用的镜像和配置。
func (r *rollout) wanted(ctx context.Context, name string) (version, error) {
	api, err := r.service(ctx)
	if err != nil {
		return version{}, err
	}
	image, err := r.imageID(ctx, api.Image) // worker 和 api 用同一个镜像
	if err != nil {
		return version{}, err
	}
	line, err := r.docker(ctx, r.composeArgs("config", "--hash", name)...)
	if err != nil {
		return version{}, err
	}
	hash, found := strings.CutPrefix(line, name+" ")
	if !found || hash == "" {
		return version{}, errors.New("看不懂 docker compose config --hash 的输出")
	}
	return version{image: image, hash: hash}, nil
}

func (r *rollout) imageID(ctx context.Context, image string) (string, error) {
	return r.docker(ctx, "image", "inspect", "--format", "{{.Id}}", image)
}

func (r *rollout) tag(ctx context.Context, image, tag string) error {
	_, err := r.docker(ctx, "tag", image, tag)
	return err
}

func (r *rollout) composeArgs(args ...string) []string {
	return append(slices.Clone(r.compose), args...)
}

// gatewayErrors 是网关启动以来，各个实例上出错的请求总数；只用来算差值，读不到就当 0。
func (r *rollout) gatewayErrors(ctx context.Context) int {
	servers, err := r.servers(ctx)
	if err != nil {
		return 0
	}
	_, all := gateway.Split(servers, "")
	return all.Bad
}

// siblingTag 是同一个镜像的另一个标签：gostream-api:dev、previous → gostream-api:previous。
func siblingTag(image, tag string) string {
	if i := strings.LastIndex(image, ":"); i > strings.LastIndex(image, "/") {
		image = image[:i]
	}
	return image + ":" + tag
}

func short(image string) string {
	image = strings.TrimPrefix(image, "sha256:")
	return image[:min(12, len(image))]
}

func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
