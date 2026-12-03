import { nextTick, onUnmounted, watch, type Ref } from 'vue'
import type {
  NavigationFailure,
  RouteLocationNormalized,
  RouteLocationNormalizedLoaded,
  Router,
} from 'vue-router'

interface SavedScroll {
  el: HTMLElement
  top: number
  left: number
}

/** 跳过由第三方库或组件内部全权控制滚动的区域，避免与 refit/光标滚动冲突。 */
function isIgnoredScrollElement(el: HTMLElement): boolean {
  return !!(
    el.closest('[data-scroll-ignore]') ||
    el.closest('.xterm') ||
    el.closest('.cm-editor')
  )
}

/**
 * 尝试把指定元素滚回目标偏移；若内部异步内容尚未撑开（例如切换 Tab 后懒加载面板
 * 正在请求数据），短时监听子内容尺寸与 DOM 变更并在高度就绪后补回，用户主动交互或
 * 超时即停止，避免被中间态的 0 高度吞掉。
 */
function waitAndRestoreElement(
  el: HTMLElement,
  top: number,
  left: number,
  isCancelled: () => boolean,
  onSyncWrite?: () => void,
  onSettled?: () => void,
): () => void {
  const tryApply = (): boolean => {
    if (isCancelled() || !el.isConnected) return true
    onSyncWrite?.()
    if (el.scrollTop !== top) el.scrollTop = top
    if (el.scrollLeft !== left) el.scrollLeft = left
    if (top === 0 && left === 0) return true
    const maxTop = Math.max(0, el.scrollHeight - el.clientHeight)
    const maxLeft = Math.max(0, el.scrollWidth - el.clientWidth)
    return maxTop >= top && maxLeft >= left
  }

  if (tryApply()) {
    onSettled?.()
    return () => {}
  }

  let done = false
  let timer: ReturnType<typeof setTimeout> | null = null
  let observer: ResizeObserver | null = null
  let mutObserver: MutationObserver | null = null

  const cleanup = () => {
    if (done) return
    done = true
    if (timer) clearTimeout(timer)
    observer?.disconnect()
    mutObserver?.disconnect()
    for (const evt of ['wheel', 'touchstart', 'pointerdown', 'keydown'] as const) {
      el.removeEventListener(evt, cleanup)
    }
    onSettled?.()
  }

  const check = () => {
    if (done || tryApply()) cleanup()
  }

  for (const evt of ['wheel', 'touchstart', 'pointerdown', 'keydown'] as const) {
    el.addEventListener(evt, cleanup, { passive: true, once: true })
  }
  if (typeof ResizeObserver !== 'undefined') {
    observer = new ResizeObserver(check)
    observer.observe(el)
    if (el.firstElementChild) observer.observe(el.firstElementChild)
  }
  mutObserver = new MutationObserver(() => {
    if (!done && observer && el.firstElementChild) {
      observer.observe(el.firstElementChild)
    }
    check()
  })
  mutObserver.observe(el, { childList: true, subtree: true })
  timer = setTimeout(cleanup, 1500)

  return cleanup
}

export interface RouteScrollMemoryOptions {
  router: Router
  containerRef: Ref<HTMLElement | null>
  getKey: (route: RouteLocationNormalized | RouteLocationNormalizedLoaded) => string
}

/**
 * 为 `<KeepAlive>` 缓存的多页签路由保存/恢复内部容器滚动位置。
 *
 * Vue `<KeepAlive>` 切走组件时会将其 DOM 移出文档流，浏览器会自动将内部可滚动容器
 * 的 `scrollTop`/`scrollLeft` 重置为 0。本 composable 在路由离场前快照已滚动容器，
 * 并在切回挂载完成（`nextTick` + 下一帧渲染）后按原元素引用回写滚动偏移。
 */
export function useRouteScrollMemory(options: RouteScrollMemoryOptions) {
  const { router, containerRef, getKey } = options

  const trackedByKey = new Map<string, Set<HTMLElement>>()
  const snapshots = new Map<string, SavedScroll[]>()

  let currentKey = getKey(router.currentRoute.value)
  let transitioning = false
  let restoreGen = 0
  let pendingFromKey: string | null = null
  let cancelPendingWaiters: Array<() => void> = []

  function cancelWaiters() {
    for (const fn of cancelPendingWaiters) fn()
    cancelPendingWaiters = []
  }

  function onScrollCapture(e: Event) {
    if (transitioning) return
    const target = e.target
    if (!(target instanceof HTMLElement)) return
    if (isIgnoredScrollElement(target)) return
    const key = currentKey
    if (!key) return
    let set = trackedByKey.get(key)
    if (!set) {
      set = new Set<HTMLElement>()
      trackedByKey.set(key, set)
    }
    set.add(target)
  }

  function captureSnapshot(key: string) {
    const tracked = trackedByKey.get(key)
    if (!tracked || tracked.size === 0) {
      snapshots.delete(key)
      return
    }
    const nextList: SavedScroll[] = []
    for (const el of Array.from(tracked)) {
      if (!el.isConnected) {
        tracked.delete(el)
        continue
      }
      if (isIgnoredScrollElement(el)) continue
      const top = el.scrollTop
      const left = el.scrollLeft
      if (top > 0 || left > 0) {
        nextList.push({ el, top, left })
      }
    }
    if (nextList.length > 0) {
      snapshots.set(key, nextList)
    } else {
      snapshots.delete(key)
    }
  }

  function applySnapshotList(saved: SavedScroll[] | undefined, gen: number) {
    if (!saved || saved.length === 0) return
    for (const { el, top, left } of saved) {
      if (!el.isConnected || isIgnoredScrollElement(el)) continue
      const cancel = waitAndRestoreElement(
        el,
        top,
        left,
        () => gen !== restoreGen,
      )
      cancelPendingWaiters.push(cancel)
    }
  }

  async function restoreSnapshot(key: string) {
    cancelWaiters()
    const gen = ++restoreGen
    const saved = snapshots.get(key)
    await nextTick()
    if (gen !== restoreGen) return
    applySnapshotList(saved, gen)
    requestAnimationFrame(() => {
      if (gen !== restoreGen) return
      if (saved) {
        for (const { el, top, left } of saved) {
          if (!el.isConnected || isIgnoredScrollElement(el)) continue
          if (el.scrollTop !== top) el.scrollTop = top
          if (el.scrollLeft !== left) el.scrollLeft = left
        }
      }
      transitioning = false
    })
  }

  const removeBeforeEach = router.beforeEach((to, from) => {
    const fromKey = getKey(from)
    const toKey = getKey(to)
    // 同一 KeepAlive 实例内的 query 切换（如 HostDetail ?tab= / Settings ?s=）由页面内接管
    if (fromKey === toKey) {
      pendingFromKey = null
      return
    }
    cancelWaiters()
    captureSnapshot(fromKey)
    pendingFromKey = fromKey
    transitioning = true
  })

  const removeAfterEach = router.afterEach((to, _from, failure?: NavigationFailure | void) => {
    if (failure) {
      currentKey = getKey(router.currentRoute.value)
      transitioning = false
      pendingFromKey = null
      return
    }
    const toKey = getKey(to)
    const prevKey = pendingFromKey
    pendingFromKey = null
    currentKey = toKey
    if (!prevKey || prevKey === toKey) {
      transitioning = false
      return
    }
    void restoreSnapshot(toKey)
  })

  const stopWatchContainer = watch(
    containerRef,
    (el, prev) => {
      prev?.removeEventListener('scroll', onScrollCapture, true)
      el?.addEventListener('scroll', onScrollCapture, { capture: true, passive: true })
    },
    { immediate: true },
  )

  onUnmounted(() => {
    cancelWaiters()
    removeBeforeEach()
    removeAfterEach()
    stopWatchContainer()
    containerRef.value?.removeEventListener('scroll', onScrollCapture, true)
    trackedByKey.clear()
    snapshots.clear()
  })

  /** 清理已关闭页签的滚动快照，避免无用 DOM 引用残留。 */
  function prune(aliveKeys: Set<string>) {
    for (const k of Array.from(snapshots.keys())) {
      if (!aliveKeys.has(k)) snapshots.delete(k)
    }
    for (const k of Array.from(trackedByKey.keys())) {
      if (!aliveKeys.has(k)) trackedByKey.delete(k)
    }
  }

  return { prune }
}

/**
 * 为同一组件内共享同一个外层滚动容器的多子页签/分区记忆各自滚动位置
 * （如 HostDetail 的 `.sub-view-pane`、SettingsLayout 的 `.settings-content`）。
 */
export function useScopedContainerScroll(
  containerRef: Ref<HTMLElement | null>,
  scopeKey: Ref<string>,
) {
  const saved = new Map<string, { top: number; left: number }>()
  let restoreGen = 0
  let cancelWaiter: (() => void) | null = null
  let pendingRestoreActive = false

  function onScroll() {
    if (pendingRestoreActive) return
    const el = containerRef.value
    const key = scopeKey.value
    if (!el || !key) return
    if (el.scrollTop === 0 && el.scrollLeft === 0) {
      saved.delete(key)
    } else {
      saved.set(key, { top: el.scrollTop, left: el.scrollLeft })
    }
  }

  async function restoreNow() {
    cancelWaiter?.()
    cancelWaiter = null
    const el = containerRef.value
    const key = scopeKey.value
    if (!el || !key) return
    const gen = ++restoreGen
    const pos = saved.get(key) ?? { top: 0, left: 0 }
    pendingRestoreActive = true
    await nextTick()
    if (gen !== restoreGen) return
    const target = containerRef.value
    if (!target) {
      pendingRestoreActive = false
      return
    }
    cancelWaiter = waitAndRestoreElement(
      target,
      pos.top,
      pos.left,
      () => gen !== restoreGen || scopeKey.value !== key,
      undefined,
      () => {
        if (gen === restoreGen) {
          // 延后一个微任务再放开 scroll 捕获，避免同步赋值触发的异步 scroll 事件把 0 回写
          requestAnimationFrame(() => {
            if (gen === restoreGen) pendingRestoreActive = false
          })
        }
      },
    )
  }

  const stopWatchScope = watch(scopeKey, (next, prev) => {
    if (next !== prev) {
      void restoreNow()
    }
  })

  const stopWatchEl = watch(
    containerRef,
    (el, prev) => {
      prev?.removeEventListener('scroll', onScroll)
      el?.addEventListener('scroll', onScroll, { passive: true })
    },
    { immediate: true },
  )

  onUnmounted(() => {
    cancelWaiter?.()
    stopWatchScope()
    stopWatchEl()
    containerRef.value?.removeEventListener('scroll', onScroll)
    saved.clear()
  })

  return { restoreNow }
}
