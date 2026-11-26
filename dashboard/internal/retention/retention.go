// Package retention 周期删除超保留期的数据。两条策略互相独立:
//   - 原始检测结果 + 已定稿轮次 + 状态变动记录:store.DefaultResultRetentionDays 天,
//     后台可配(1~365);三者在同一条保留期下对账(轮次曾设计为永不清理,现纳入,
//     见 store.PruneOldRounds 的说明;状态变动记录关联轮次取展示明细,跟随清理)。
//   - 小时级聚合:store.HourlyStatsRetentionDays 天,固定不可配。
//
// 启动后延迟一小段跑首轮,随后每小时对账。首轮**不能**同步跑:cmd/main.go 在
// s.Run() 之前调用 Start(),同步清理会把「开始监听」一起堵在后面 —— 库大时线上
// 表现就是日志停在「已加载地域库」之后好几分钟才起服务。
package retention

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/gogf/gf/v2/frame/g"

	"github.com/uptimemesh/dashboard/internal/store"
)

const (
	// firstRunDelay 首轮清理的延迟:先让 s.Run() 把监听建起来(只是内存里的路由
	// 绑定,毫秒级),清理不必和启动抢 CPU/IO;几秒的延迟对首轮数据新鲜度无影响。
	firstRunDelay = 3 * time.Second
	// runTimeout 单轮清理的总时限(兜底)。单批行数与批数上限已经把工作量框住,这里
	// 只防「某条语句卡在磁盘 I/O 上不返回」长期占住唯一写连接:到点后本轮剩余策略
	// 直接跳过,下一轮(每小时)继续 —— 每批都是独立事务,中途停下不会留下半批数据。
	runTimeout = 10 * time.Minute
	// slowRunThreshold 单轮耗时超过它时,即使一条都没删也打一行日志。清理变慢是
	// 磁盘/索引/积压出问题的第一信号,不该只靠「没有日志」来体现。
	slowRunThreshold = 5 * time.Second
)

type Task struct {
	st    *store.Store
	every time.Duration
}

func New(st *store.Store) *Task {
	return &Task{st: st, every: time.Hour}
}

// Start 在 ctx 存续期间循环执行清理;ctx 取消即退出。
//
// 首轮在后台延迟执行,不走启动关键路径:调用方(main)在 HTTP 监听之前调用本方法。
// 曾经这里是直接 t.once(ctx) 同步跑,清理一旦变慢(全表扫描、大量积压),整个进程
// 就卡在启动路径上,端口不监听、前端与反代只能干等。
func (t *Task) Start(ctx context.Context) {
	go func() {
		select {
		case <-ctx.Done():
			return
		case <-time.After(firstRunDelay):
		}
		t.once(ctx)

		ticker := time.NewTicker(t.every)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				t.once(ctx)
			}
		}
	}()
}

// RunOnce 供测试直接调用(同步跑一轮,不带启动延迟)。
func (t *Task) RunOnce(ctx context.Context) { t.once(ctx) }

// pruneStep 是一条清理策略:name/unit 只用于日志,run 返回删除行数与
// 「是否达到本轮的批次上限」(true 表示可能仍有积压)。
type pruneStep struct {
	name string
	unit string
	run  func(context.Context) (int64, bool, error)
}

// once 依次执行四条独立策略,最后汇总成一行日志。
//
// 分成四条而不是串在一个流程里:小时聚合的保留期是固定值,不依赖 settings ——
// 读配置失败(库异常)时不该连带跳过它。同理,单条策略失败只记日志,不影响其余。
func (t *Task) once(ctx context.Context) {
	started := time.Now()
	runCtx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()

	steps := []pruneStep{
		{"原始检测结果", "条", t.pruneResults},
		{"已定稿轮次", "个", t.pruneRounds},
		{"状态变动记录", "条", t.pruneStateChanges},
		{"小时级聚合", "个", t.pruneHourlyStats},
	}

	var (
		total   int64
		counts  = make([]string, 0, len(steps))
		backlog []string
		failed  bool
	)
	for _, step := range steps {
		if runCtx.Err() != nil {
			g.Log().Warningf(ctx, "保留期清理已达单轮时限 %s,「%s」及其后的清理留待下一轮",
				runTimeout, step.name)
			break
		}
		n, more, err := step.run(runCtx)
		if err != nil {
			failed = true
			g.Log().Errorf(ctx, "清理%s失败: %v", step.name, err)
			continue
		}
		total += n
		counts = append(counts, fmt.Sprintf("%s %d %s", step.name, n, step.unit))
		if more {
			backlog = append(backlog, step.name)
		}
	}

	// 平稳期(通常一条都没删、也没超时)不出声:每小时一行噪音没有必要。
	// 有删除、有积压、有失败或明显变慢时才打这一行 —— 它同时是「首轮清理耗时」
	// 的唯一观测点(首轮已经不在启动路径上,只能从日志看它跑得怎么样)。
	elapsed := time.Since(started)
	if total > 0 || len(backlog) > 0 || failed || elapsed >= slowRunThreshold {
		g.Log().Infof(ctx, "保留期清理完成: %s(用时 %s)",
			strings.Join(counts, "、"), elapsed.Round(time.Millisecond))
	}
	if len(backlog) > 0 {
		g.Log().Warningf(ctx, "清理%s已达到单轮上限(%d 行),剩余积压留待下一轮继续",
			strings.Join(backlog, "、"), store.PruneRunLimit)
	}
}

// retentionDays 读后台配置的原始结果保留天数;未配置(0)时回落到默认值。
func (t *Task) retentionDays(ctx context.Context) (int, error) {
	settings, err := t.st.GetSettings(ctx)
	if err != nil {
		return 0, err
	}
	if settings.ResultRetentionDays <= 0 {
		return store.DefaultResultRetentionDays, nil
	}
	return settings.ResultRetentionDays, nil
}

// pruneResults 按设置里的保留期清理原始检测结果。
func (t *Task) pruneResults(ctx context.Context) (int64, bool, error) {
	days, err := t.retentionDays(ctx)
	if err != nil {
		return 0, false, fmt.Errorf("读取保留期配置失败: %w", err)
	}
	n, more, err := t.st.PruneOldResults(ctx, time.Now().AddDate(0, 0, -days))
	if err != nil {
		return n, more, fmt.Errorf("清理超过 %d 天的原始检测结果失败: %w", days, err)
	}
	return n, more, nil
}

// pruneRounds 清理超过保留期的已定稿轮次,与 pruneResults 同一条保留期、同一个截止点。
// 轮次行数与 results 同量级(每轮一行 vs 每轮每节点一行),是库文件的大头之一。
func (t *Task) pruneRounds(ctx context.Context) (int64, bool, error) {
	days, err := t.retentionDays(ctx)
	if err != nil {
		return 0, false, fmt.Errorf("读取保留期配置失败: %w", err)
	}
	n, more, err := t.st.PruneOldRounds(ctx, time.Now().AddDate(0, 0, -days))
	if err != nil {
		return n, more, fmt.Errorf("清理超过 %d 天的已定稿轮次失败: %w", days, err)
	}
	return n, more, nil
}

// pruneStateChanges 清理超过保留期的状态变动记录(与轮次同一条保留期:变动记录按
// RoundID 关联回轮次取展示明细,轮次被清后它们就是永远渲染不出来的孤儿行)。
func (t *Task) pruneStateChanges(ctx context.Context) (int64, bool, error) {
	days, err := t.retentionDays(ctx)
	if err != nil {
		return 0, false, fmt.Errorf("读取保留期配置失败: %w", err)
	}
	n, more, err := t.st.PruneOldStateChanges(ctx, time.Now().AddDate(0, 0, -days))
	if err != nil {
		return n, more, fmt.Errorf("清理超过 %d 天的状态变动记录失败: %w", days, err)
	}
	return n, more, nil
}

// pruneHourlyStats 清理超过 store.HourlyStatsRetentionDays 天的小时聚合桶。
// 保留期固定(必须覆盖最长可用率窗口 30 天),故不读 settings。
func (t *Task) pruneHourlyStats(ctx context.Context) (int64, bool, error) {
	days := store.HourlyStatsRetentionDays
	n, more, err := t.st.PruneOldHourlyStats(ctx, time.Now().AddDate(0, 0, -days))
	if err != nil {
		return n, more, fmt.Errorf("清理超过 %d 天的小时级聚合失败: %w", days, err)
	}
	return n, more, nil
}
