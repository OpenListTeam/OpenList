package cronjob

import (
	"encoding/json"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/db"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	log "github.com/sirupsen/logrus"
)

// storagesLoadGrace 是恢复同步任务前等待存储加载完成的时限。
// tache 的恢复在 NewManager 里同步执行，而存储是在另一个 goroutine 里逐个加载的；
// 只要有一个存储初始化很慢（例如挂载的远程实例连不上），无限制地等下去就会让整个
// 服务起不来。超时后跳过恢复即可：未完成的同步任务依然能在
// /api/admin/task/cron_sync/undone 里看到，调度器也会在存储加载完成后继续触发任务。
const storagesLoadGrace = 15 * time.Second

// getTaskDataFunc 返回 tache 的任务恢复函数。
// 这里先从数据库读取 JSON 文本，再转成 tache 需要的 []byte。
// 与 db.GetTaskDataFunc 一致，恢复前等待存储加载完成，
// 否则恢复的同步任务可能在嵌套挂载解析到父存储或初始化完成前就失败。
func getTaskDataFunc(key string) func() ([]byte, error) {
	return func() ([]byte, error) {
		select {
		case <-conf.StoragesLoadSignal():
		case <-time.After(storagesLoadGrace):
			log.Warnf("storages not loaded within %s, skip recovering %s tasks", storagesLoadGrace, key)
			return []byte("[]"), nil
		}
		item, err := db.GetTaskDataByType(key)
		if err != nil {
			return nil, err
		}
		return []byte(item.PersistData), nil
	}
}

// updateTaskDataFunc 返回 tache 的任务持久化函数。
// tache 传入的是 JSON 字节流；这里只保存文本，不同任务类型通过 key 隔离。
func updateTaskDataFunc(key string) func([]byte) error {
	return func(data []byte) error {
		// 只用于检查输入确实是合法 JSON，避免把损坏的任务状态写入数据库。
		var raw json.RawMessage
		if err := json.Unmarshal(data, &raw); err != nil {
			return err
		}
		return db.UpdateTaskData(&model.TaskItem{Key: key, PersistData: string(data)})
	}
}
