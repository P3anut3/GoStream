// Package gateway 读网关（HAProxy）的状态：它眼里有哪些 API 实例，每个实例接不接请求、处理了多少、出错了多少。
// 发布工具（cmd/rollout）靠它判断新实例行不行，故障演练（cmd/faultdrill）靠它看网关多久发现实例坏了。
package gateway

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
)

// Server 是网关眼里的一个实例。计数是网关启动以来的累计，而且跟着槽位走：旧实例走了，新实例可能用它的槽位，
// 接着往上加，所以只能看差值（Since）。
type Server struct {
	Address string // IP:端口；空的槽位没有地址
	Status  string // UP、DOWN、NOLB（正在停机，不给新请求）……
	Total   int    // 处理过的请求
	Bad     int    // 其中出错的：回答了 5xx、连不上、回答到一半断了
}

// Up 表示网关正在给它新请求。检查刚失败一次、还没判定的时候状态是 "UP 1/2"，请求照样给它。
func (s Server) Up() bool { return s.Status == "UP" || strings.HasPrefix(s.Status, "UP ") }

// Since 是从 start 那一刻以来的计数。
func (s Server) Since(start Server) Server {
	s.Total, s.Bad = max(0, s.Total-start.Total), max(0, s.Bad-start.Bad)
	return s
}

// Split 找出 IP 是 ip 的那个实例，其余的合成一个。
func Split(servers []Server, ip string) (own, rest Server) {
	for _, s := range servers {
		if host, _, err := net.SplitHostPort(s.Address); err == nil && ip != "" && host == ip {
			own = s
			continue
		}
		rest.Total, rest.Bad = rest.Total+s.Total, rest.Bad+s.Bad
	}
	return own, rest
}

// Read 从网关的管理端口读一次状态。address 是 host:port。
func Read(ctx context.Context, client *http.Client, address string) ([]Server, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+address+"/;csv", nil)
	if err != nil {
		return nil, err
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("读不到网关的状态: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("读不到网关的状态: HTTP %d", response.StatusCode)
	}
	return Parse(response.Body)
}

// Parse 从 HAProxy 的 CSV 状态里取出 api 这一组的实例。
func Parse(body io.Reader) ([]Server, error) {
	reader := csv.NewReader(body)
	reader.FieldsPerRecord = -1
	rows, err := reader.ReadAll()
	if err != nil || len(rows) == 0 {
		return nil, errors.New("看不懂网关的状态")
	}
	column := map[string]int{}
	for i, name := range rows[0] {
		column[strings.TrimPrefix(name, "# ")] = i
	}
	counted := []string{"hrsp_1xx", "hrsp_2xx", "hrsp_3xx", "hrsp_4xx", "hrsp_5xx", "econ", "eresp"}
	for _, name := range append([]string{"pxname", "svname", "status", "addr"}, counted...) {
		if _, ok := column[name]; !ok {
			return nil, fmt.Errorf("网关的状态里没有 %s", name)
		}
	}
	var servers []Server
	for _, row := range rows[1:] {
		if len(row) < len(rows[0]) || row[column["pxname"]] != "api" || row[column["svname"]] == "BACKEND" {
			continue
		}
		s := Server{Address: row[column["addr"]], Status: row[column["status"]]}
		for _, name := range counted {
			n, err := strconv.Atoi(row[column[name]])
			if err != nil {
				n = 0 // 空的表示还没有
			}
			s.Total += n
			if name == "hrsp_5xx" || name == "econ" || name == "eresp" {
				s.Bad += n
			}
		}
		servers = append(servers, s)
	}
	return servers, nil
}
