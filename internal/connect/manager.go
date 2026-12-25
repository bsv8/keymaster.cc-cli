package connect

import (
	"sync"

	clidb "github.com/bsv8/keymaster.cc-cli/internal/database"
)

// Manager 持有授权、审批队列与当前运行代际。
// 代际取自后台实例标识；后台重启后运行代际变化，旧授权必须重新登录。
// 许可与历史持久保存：许可按已验证 App 公钥隔离，历史与许可变更原子提交。
type Manager struct {
	auth          *AuthStore
	queue         *Queue
	payments      *PaymentStore
	launch        *LaunchStore
	apps          *AppState
	conns         *ConnectionStore
	launchHistory *LaunchHistoryStore
	activity      *ActivityStore
	dir           string
	mu            sync.Mutex
	// authMu 串行化“授权有效性校验＋许可提交”与“授权撤销/替换”：
	// 锁顺序统一为 authMu → queue → {authstore, appstate}，任何路径不得逆序持有。
	authMu     sync.Mutex
	generation string
}

// SerializedAuthChange 在授权生命周期锁内执行 fn；调用方进入时不得持有
// queue/appstate/authstore/daemon 锁（统一由外向内加锁，防止死锁）。
func (m *Manager) SerializedAuthChange(fn func()) {
	m.authMu.Lock()
	defer m.authMu.Unlock()
	fn()
}

func NewManager(protocolDir, appsDir string, db *clidb.DB) *Manager {
	return &Manager{dir: protocolDir, auth: NewAuthStore(protocolDir), queue: NewQueue(), payments: NewPaymentStore(protocolDir), launch: NewLaunchStore(), apps: NewAppState(protocolDir), conns: NewConnectionStore(), launchHistory: NewLaunchHistoryStore(protocolDir), activity: NewActivityStore(db)}
}

func (m *Manager) AuthStore() *AuthStore     { return m.auth }
func (m *Manager) Queue() *Queue             { return m.queue }
func (m *Manager) Payments() *PaymentStore   { return m.payments }
func (m *Manager) LaunchStore() *LaunchStore { return m.launch }

// Permissions 与 History 由同一 AppState 背书：许可变更与对应历史事件在同一
// 锁内一次落盘，不用两次写盘加补偿代替事务。
func (m *Manager) Permissions() *AppState             { return m.apps }
func (m *Manager) History() *AppState                 { return m.apps }
func (m *Manager) AppState() *AppState                { return m.apps }
func (m *Manager) Connections() *ConnectionStore      { return m.conns }
func (m *Manager) LaunchHistory() *LaunchHistoryStore { return m.launchHistory }
func (m *Manager) Activity() *ActivityStore           { return m.activity }

func (m *Manager) Load() error {
	if err := m.auth.Load(); err != nil {
		return err
	}
	if err := m.payments.Load(); err != nil {
		return err
	}
	if err := m.apps.Load(); err != nil {
		return err
	}
	if err := m.launchHistory.Load(); err != nil {
		return err
	}
	if err := m.activity.Load(); err != nil {
		return err
	}
	// 重启收敛：审批与 held 计划只在内存，遗留 pending 不能永久悬挂。
	// 未完成的 App 删除不持久化进度：重启后主行仍可见，由用户重新点击删除。
	return m.payments.ReconcileAfterRestart()
}

// SetGeneration 设置当前运行代际（后台实例标识），每次启动后调用一次。
func (m *Manager) SetGeneration(g string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.generation = g
}

// Generation 返回当前运行代际。
func (m *Manager) Generation() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.generation
}
