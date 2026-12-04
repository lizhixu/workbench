// 应用容器状态的中文文案与标签类型。后端 Compose 应用会聚合出 degraded /
// missing / restarting 等状态，直接 {{state}} 直出会把英文漏到中文界面，
// 列表页与详情页共用这一份映射（新增状态时只改这里）。
export type AppStateTagType = 'default' | 'success' | 'warning' | 'error' | 'info'

export function appStateLabel(state?: string): string {
  switch (state) {
    case 'running':
      return '运行中'
    case 'restarting':
      return '重启中'
    case 'degraded':
      return '部分运行'
    case 'missing':
      return '容器缺失'
    case 'exited':
      return '已停止'
    case 'dead':
      return '已停止'
    case 'paused':
      return '已暂停'
    case 'created':
      return '已创建'
    case 'removing':
      return '删除中'
    case 'undeployed':
      return '未部署'
    // UI-derived, never sent by the API: an app that has no container and no
    // successful deploy looks identical to "never deployed", so the detail
    // page promotes it to this state when the newest deploy record failed.
    case 'deploy_failed':
      return '部署失败'
    case 'unknown':
    case '':
    case undefined:
      return '未知'
    default:
      return state
  }
}

export function appStateTagType(state?: string): AppStateTagType {
  switch (state) {
    case 'running':
      return 'success'
    case 'restarting':
    case 'removing':
      return 'info'
    case 'degraded':
    case 'paused':
    case 'created':
    case 'unknown':
      return 'warning'
    case 'missing':
    case 'dead':
    case 'exited':
    case 'deploy_failed':
      return 'error'
    default:
      return 'default'
  }
}
