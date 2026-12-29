package rpc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/r0n9/nodekeep/model"
	"github.com/r0n9/nodekeep/pkg/geoip"
	pb "github.com/r0n9/nodekeep/proto"
	"github.com/r0n9/nodekeep/service/dao"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
)

const (
	// TaskHeartbeatHeader 由新版 Agent 在 RequestTask 请求头中声明，
	// 服务端仅对携带该声明且值为 "1" 的流发送心跳，避免老 Agent 误上报写脏库。
	TaskHeartbeatHeader   = "x-nodekeep-heartbeat"
	taskHeartbeatInterval = 30 * time.Second
)

var errTaskStreamDetached = errors.New("task stream detached")

type ProbeHandler struct {
	Auth *AuthHandler
}

// certNotAfterLayout 与 agent 上报的 cert.NotAfter（time.Time.String()）格式一致。
const certNotAfterLayout = "2006-01-02 15:04:05 -0700 MST"

// parseCertNotAfter 从 "Issuer|NotAfter" 形式的证书字段里解析到期时间。
// 字段缺失或时间格式不符时返回 false，调用方据此跳过判断，
// 避免零值时间被误判成「已过期」而误报。
func parseCertNotAfter(parts []string) (time.Time, bool) {
	if len(parts) < 2 {
		return time.Time{}, false
	}
	notAfter, err := time.Parse(certNotAfterLayout, parts[1])
	if err != nil {
		return time.Time{}, false
	}
	return notAfter, true
}

func (s *ProbeHandler) ReportTask(c context.Context, r *pb.TaskResult) (*pb.Receipt, error) {
	var err error
	var clientID uint64
	if clientID, err = s.Auth.Check(c); err != nil {
		return nil, err
	}
	if r.GetType() == model.TaskTypeHeartbeat {
		return &pb.Receipt{Proced: true}, nil
	}
	if r.GetType() == model.TaskTypeHTTPGET {
		// SSL 证书报警
		var errMsg string
		if strings.HasPrefix(r.GetData(), "SSL证书错误：") {
			// 排除 i/o timeont、connection timeout、EOF 错误
			if !strings.HasSuffix(r.GetData(), "timeout") &&
				r.GetData() != "EOF" &&
				!strings.HasSuffix(r.GetData(), "timed out") {
				errMsg = r.GetData()
			}
		} else {
			var last model.MonitorHistory
			var newCert = strings.Split(r.GetData(), "|")
			// 解析失败说明上报格式异常（旧版 agent、字段被截断等）。
			// 此时放弃全部判断：零值时间会被当成「已过期」，宁可漏报也不要误报。
			if expiresNew, ok := parseCertNotAfter(newCert); ok {
				// 证书过期提醒
				if expiresNew.Before(time.Now().AddDate(0, 0, 7)) {
					errMsg = fmt.Sprintf(
						"SSL证书将在七天内过期，过期时间：%s。",
						expiresNew.Format("2006-01-02 15:04:05"))
				}
				// 证书变更提醒
				if err := dao.DB.Where("monitor_id = ? AND data LIKE ?", r.GetId(), "%|%").Order("id DESC").First(&last).Error; err == nil {
					var oldCert = strings.Split(last.Data, "|")
					// 旧记录解析不出来时不比变更，否则零值时间会让每次上报都触发变更提醒
					expiresOld, oldOk := parseCertNotAfter(oldCert)
					if last.Data != "" && oldOk && oldCert[0] != newCert[0] && !expiresNew.Equal(expiresOld) {
						errMsg = fmt.Sprintf(
							"SSL证书变更，旧：%s, %s 过期；新：%s, %s 过期。",
							oldCert[0], expiresOld.Format("2006-01-02 15:04:05"), newCert[0], expiresNew.Format("2006-01-02 15:04:05"))
					}
				}
			}
		}
		if errMsg != "" {
			var monitor model.Monitor
			dao.DB.First(&monitor, "id = ?", r.GetId())
			dao.SendNotification(fmt.Sprintf("服务监控：%s %s", monitor.Name, errMsg), true)
		}
	}
	if r.GetType() == model.TaskTypeCommand {
		// 处理上报的计划任务
		dao.CronLock.RLock()
		defer dao.CronLock.RUnlock()
		cr := dao.Crons[r.GetId()]
		if cr != nil {
			if cr.PushSuccessful && r.GetSuccessful() {
				dao.SendNotification(fmt.Sprintf("成功计划任务：%s ，服务器：%d，日志：\n%s", cr.Name, clientID, r.GetData()), false)
			}
			if !r.GetSuccessful() {
				dao.SendNotification(fmt.Sprintf("失败计划任务：%s ，服务器：%d，日志：\n%s", cr.Name, clientID, r.GetData()), false)
			}
			dao.DB.Model(cr).Updates(model.Cron{
				LastExecutedAt: time.Now().Add(time.Second * -1 * time.Duration(r.GetDelay())),
				LastResult:     r.GetSuccessful(),
			})
		}
	} else {
		// 存入历史记录
		mh := model.PB2MonitorHistory(r)
		if err := dao.DB.Create(&mh).Error; err != nil {
			return nil, err
		}
	}
	return &pb.Receipt{Proced: true}, nil
}

func (s *ProbeHandler) RequestTask(h *pb.Host, stream pb.ProbeService_RequestTaskServer) error {
	var clientID uint64
	var err error
	if clientID, err = s.Auth.Check(stream.Context()); err != nil {
		return err
	}
	closeCh := make(chan error, 1)
	dao.AttachTaskStream(clientID, stream, closeCh)
	defer dao.DetachTaskStream(clientID, stream)

	if !supportsTaskHeartbeat(stream.Context()) {
		select {
		case err = <-closeCh:
			return err
		case <-stream.Context().Done():
			return stream.Context().Err()
		}
	}

	if err = stream.SendHeader(metadata.MD{}); err != nil {
		return err
	}
	sendHeartbeat := func() error {
		target, ok := dao.TaskTargetForStream(clientID, stream)
		if !ok {
			return errTaskStreamDetached
		}
		return target.Send(&pb.Task{Type: model.TaskTypeHeartbeat})
	}
	return serveTaskStream(stream.Context(), closeCh, sendHeartbeat, taskHeartbeatInterval)
}

func supportsTaskHeartbeat(ctx context.Context) bool {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return false
	}
	for _, value := range md.Get(TaskHeartbeatHeader) {
		if strings.TrimSpace(value) == "1" {
			return true
		}
	}
	return false
}

func serveTaskStream(ctx context.Context, closeCh <-chan error, sendHeartbeat func() error, interval time.Duration) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case err := <-closeCh:
			return err
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if err := sendHeartbeat(); err != nil {
				return err
			}
		}
	}
}

func (s *ProbeHandler) ReportSystemState(c context.Context, r *pb.State) (*pb.Receipt, error) {
	var clientID uint64
	var err error
	if clientID, err = s.Auth.Check(c); err != nil {
		return nil, err
	}
	state := model.PB2State(r)
	dao.UpdateServerState(clientID, state, time.Now())
	return &pb.Receipt{Proced: true}, nil
}

func (s *ProbeHandler) ReportSystemInfo(c context.Context, r *pb.Host) (*pb.Receipt, error) {
	var clientID uint64
	var err error
	if clientID, err = s.Auth.Check(c); err != nil {
		return nil, err
	}
	host := model.PB2Host(r)
	fillClientIPFromContext(c, &host)
	name, oldIP, newIP, changed := dao.UpdateServerHost(clientID, host, dao.Conf.EnableIPChangeNotification)
	if changed {
		dao.SendNotification(fmt.Sprintf(
			"IP变更提醒 服务器：%s ，旧IP：%s，新IP：%s。",
			name, oldIP, newIP), true)
	}
	return &pb.Receipt{Proced: true}, nil
}

func fillClientIPFromContext(ctx context.Context, host *model.Host) {
	if host == nil {
		return
	}
	ipv4, ipv6 := geoip.ExtractIPs(host.IP)
	if ipv4 != "" || ipv6 != "" {
		return
	}
	if ip := clientIPFromContext(ctx); ip != "" {
		host.IP = ip
	}
}

func clientIPFromContext(ctx context.Context) string {
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		for _, key := range []string{"x-forwarded-for", "x-real-ip", "cf-connecting-ip"} {
			for _, value := range md.Get(key) {
				if ip := firstValidIP(value); ip != "" {
					return ip
				}
			}
		}
	}
	if p, ok := peer.FromContext(ctx); ok && p.Addr != nil {
		return firstValidIP(p.Addr.String())
	}
	return ""
}

func firstValidIP(raw string) string {
	for _, part := range strings.Split(raw, ",") {
		candidate := strings.TrimSpace(part)
		if candidate == "" {
			continue
		}
		if host, _, err := net.SplitHostPort(candidate); err == nil {
			candidate = host
		}
		candidate = strings.Trim(candidate, "[]")
		if ip := net.ParseIP(candidate); ip != nil {
			return ip.String()
		}
	}
	return ""
}
