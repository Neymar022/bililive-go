import { test, expect, type Page } from '@playwright/test';

test('任务页只读取当前页，展开才获取日志，翻页和筛选由服务端处理', async ({ page }) => {
  const requests: string[] = [];
  let total = 21;
  const stats = { max_concurrent: 3, running_count: 0, pending_count: 0, failed_count: 1, cancelled_count: 0, completed_count: 20 };
  await page.route('**/api/pipeline/tasks**', async route => {
    const url = new URL(route.request().url());
    const path = url.pathname.replace('/api/pipeline/tasks', '');
    requests.push(path);
    if (path === '/page') {
      const offset = Number(url.searchParams.get('offset'));
      const limit = Number(url.searchParams.get('limit'));
      const failed = url.searchParams.get('status') === 'failed';
      const count = failed ? 1 : total;
      const tasks = Array.from({ length: Math.max(0, Math.min(limit, count - offset)) }, (_, index) => ({
        id: failed ? 21 : offset + index + 1, room_name: failed ? '筛选后的任务' : `测试房间-${offset + index + 1}`,
        status: failed ? 'failed' : 'completed', stage_names: ['fix_flv'], current_stage: 0, progress: 100,
      }));
      return route.fulfill({ json: { tasks, stats, total: count } });
    }
    if (path === '/1') {
      return route.fulfill({ json: {
        id: 1, status: 'completed', pipeline_config: { stages: [{ name: 'fix_flv' }] },
        stage_results: [{ stage_name: 'fix_flv', status: 'completed', logs: '详情独有的日志' }],
      } });
    }
    return route.fulfill({ status: 400 });
  });

  await page.goto('/#/tasks');
  const rows = page.locator('.task-list-container .ant-table-row');
  await expect(rows).toHaveCount(20);
  expect(requests).toEqual(['/page']);
  await rows.first().click();
  await page.locator('.ant-table-expanded-row .ant-collapse-header').click();
  await expect(page.getByText('详情独有的日志')).toBeVisible();
  expect(requests).toEqual(['/page', '/1']);
  await rows.first().click();
  await expect(page.getByText('详情独有的日志')).toBeHidden();

  const next = page.locator('.task-list-container .ant-pagination-next');
  await next.click();
  await expect(rows).toHaveCount(1);
  await expect(rows.first()).toContainText('测试房间-21');
  // 模拟末页最后一条记录被其他客户端删除。
  total = 20;
  await page.locator('.task-list-container button').filter({ hasText: /刷\s*新/ }).click();
  await expect(rows).toHaveCount(20);
  total = 21;
  await page.locator('.task-list-container button').filter({ hasText: /刷\s*新/ }).click();
  await next.click();
  await expect(rows.first()).toContainText('测试房间-21');
  await page.getByText('查看失败任务', { exact: true }).click();
  await expect(rows.first()).toContainText('筛选后的任务');
  expect(requests.filter(path => path !== '/page')).toEqual(['/1']);
});

async function mockTaskEvents(page: Page) {
  await page.addInitScript(() => {
    class TestSource extends EventTarget {
      forward = (e: Event) => this.dispatchEvent(new MessageEvent('pipeline_task_update', {
        data: JSON.stringify({ data: { id: (e as CustomEvent).detail } }),
      }));
      constructor(url: string) {
        super();
        if (new URL(url, location.href).searchParams.get('pipeline') === 'id') window.addEventListener('任务变化', this.forward);
      }
      close() { window.removeEventListener('任务变化', this.forward); }
    }
    Object.defineProperty(window, 'EventSource', { value: TestSource });
  });
}

test('实时通知合并刷新，仅更新已展开且发生变化的详情', async ({ page }) => {
  let pages = 0;
  let details = 0;
  const row = { id: 1, status: 'failed', stage_names: [], current_stage: 0, progress: 0 };
  await mockTaskEvents(page);
  await page.route('**/api/pipeline/tasks/page?*', route => route.fulfill({ json: {
    tasks: [{ ...row, room_name: '列表版本' + ++pages }], total: 1,
    stats: { max_concurrent: 3, running_count: 0, pending_count: 0, failed_count: 1, cancelled_count: 0, completed_count: 0 },
  } }));
  await page.route('**/api/pipeline/tasks/1', route => route.fulfill({ json: {
    ...row, error_message: '详情版本' + ++details,
  } }));
  await page.goto('/#/tasks');
  await page.getByText('列表版本1').click();
  await expect(page.getByText('详情版本1')).toBeVisible();
  const notify = (id: number) => page.evaluate(n => {
    for (let i = 0; i < 6; i++) window.dispatchEvent(new CustomEvent('任务变化', { detail: n }));
  }, id);
  await notify(2);
  await expect(page.getByText('列表版本2')).toBeVisible();
  await notify(1);
  await expect(page.getByText('列表版本3')).toBeVisible();
  await expect(page.getByText('详情版本2')).toBeVisible();
  expect(details).toBe(2);
  expect(pages).toBe(3);
});

test('详情在连续更新时能完成，关闭后不再刷新', async ({ page }) => {
  await mockTaskEvents(page);
  const row = { id: 1, status: 'failed', stage_names: [], current_stage: 0, progress: 0 };
  let pages = 0;
  let details = 0;
  let release!: () => void;
  const slowResponse = new Promise<void>(resolve => { release = resolve; });
  await page.route('**/api/pipeline/tasks/page?*', route => route.fulfill({ json: {
    tasks: [{ ...row, room_name: '列表版本' + ++pages }], total: 1,
    stats: { max_concurrent: 3, running_count: 0, pending_count: 0, failed_count: 1, cancelled_count: 0, completed_count: 0 },
  } }));
  await page.route('**/api/pipeline/tasks/1', async route => {
    const n = ++details;
    if (n === 1) await slowResponse;
    await route.fulfill({ json: { ...row, error_message: '详情版本' + n } });
  });
  await page.goto('/#/tasks');
  const notify = () => page.evaluate(() => window.dispatchEvent(new CustomEvent('任务变化', { detail: 1 })));
  await page.getByText('列表版本1').click();
  await expect.poll(() => details).toBe(1);
  for (let n = 2; n <= 4; n++) {
    await notify();
    await expect(page.getByText('列表版本' + n)).toBeVisible();
  }
  release();
  await expect(page.getByText('详情版本2')).toBeVisible();
  expect(details).toBe(2);
  await page.getByText('列表版本4').click();
  await notify();
  await expect(page.getByText('列表版本5')).toBeVisible();
  expect(details).toBe(2);
});

test('较慢的旧页响应不会覆盖新筛选结果', async ({ page }) => {
  let release!: () => void;
  const delayed = new Promise<void>(resolve => { release = resolve; });
  await page.route('**/api/pipeline/tasks/page?*', async route => {
    const q = new URL(route.request().url()).searchParams;
    const failed = q.get('status') === 'failed';
    if (q.get('offset') === '20') await delayed;
    const tasks = Array.from({ length: failed ? 1 : 20 }, (_, i) => ({
      id: i + 1, room_name: failed ? '当前筛选' : '原页面', status: failed ? 'failed' : 'completed',
      stage_names: [], current_stage: 0, progress: 0,
    }));
    await route.fulfill({ json: {
      tasks, total: failed ? 1 : 40,
      stats: { max_concurrent: 3, running_count: 0, pending_count: 0, failed_count: 1, cancelled_count: 0, completed_count: 39 },
    } });
  });
  await page.goto('/#/tasks');
  const waiting = page.waitForRequest(r => new URL(r.url()).searchParams.get('offset') === '20');
  await page.locator('.task-list-container .ant-pagination-next').click();
  const slow = await waiting;
  await page.getByText('查看失败任务', { exact: true }).click();
  await expect(page.getByText('当前筛选')).toBeVisible();
  release();
  await slow.response();
  await expect(page.getByText('当前筛选')).toBeVisible();
  await expect(page.getByText('原页面')).toHaveCount(0);
});

test('定时刷新不打断慢分页，操作按钮不会使用过期详情', async ({ page }) => {
  await mockTaskEvents(page);
  await page.addInitScript(() => {
    const normal = window.setInterval.bind(window);
    window.setInterval = ((handler: TimerHandler, ms: number, ...args: unknown[]) => {
      if (ms === 30000 && typeof handler === 'function') {
        window.addEventListener('模拟轮询', () => handler(...args));
        return 0;
      }
      return normal(handler, ms, ...args);
    }) as typeof window.setInterval;
  });
  let pages = 0;
  let details = 0;
  let releasePage!: () => void;
  let releaseDetail!: () => void;
  const firstPage = new Promise<void>(resolve => { releasePage = resolve; });
  const nextDetail = new Promise<void>(resolve => { releaseDetail = resolve; });
  await page.route('**/api/pipeline/tasks/page?*', async route => {
    const n = ++pages;
    if (n === 1) await firstPage;
    await route.fulfill({ json: {
      tasks: [{ id: 1, status: n === 1 ? 'running' : 'pending', room_name: '列表版本' + n, stage_names: [], current_stage: 0, progress: 0 }],
      total: 1, stats: { max_concurrent: 3, running_count: n === 1 ? 1 : 0, pending_count: n === 1 ? 0 : 1, failed_count: 0, cancelled_count: 0, completed_count: 0 },
    } });
  });
  await page.route('**/api/pipeline/tasks/1', async route => {
    const n = ++details;
    if (n > 1) await nextDetail;
    await route.fulfill({ json: { id: 1, status: n === 1 ? 'running' : 'pending', error_message: '详情版本' + n } });
  });
  await page.goto('/#/tasks');
  await expect.poll(() => pages).toBe(1);
  await page.evaluate(() => window.dispatchEvent(new Event('模拟轮询')));
  releasePage();
  await page.getByText('列表版本1').click({ timeout: 5000 });
  const cancel = page.getByText('取消任务', { exact: true });
  await expect(cancel).toBeVisible();
  // 假设任务 1 的状态通知丢失，其他任务的通知也会带回任务 1 的新状态。
  await page.evaluate(() => window.dispatchEvent(new CustomEvent('任务变化', { detail: 2 })));
  await expect(page.getByText('列表版本2')).toBeVisible();
  await expect(cancel).toBeHidden();
  releaseDetail();
  await expect(page.getByText('详情版本2')).toBeVisible();
  await expect(cancel).toBeHidden();
});

test('字幕提交暂停时说明原因和等待任务数，恢复后横幅消失', async ({ page }) => {
  let status: Record<string, unknown> = { accepting: false, configured_accepting: false, reason_code: 'worker_submissions_paused', waiting_tasks: 56 };
  await page.route('**/api/pipeline/worker-submissions', route => route.fulfill({ json: status }));
  await page.route('**/api/pipeline/tasks/page?*', route => route.fulfill({ json: {
    tasks: [], total: 0,
    stats: { max_concurrent: 3, running_count: 0, pending_count: 56, failed_count: 0, cancelled_count: 0, completed_count: 0 },
  } }));
  const refresh = () => page.locator('.task-list-container button').filter({ hasText: /刷\s*新/ }).click();
  await page.goto('/#/tasks');
  const banner = page.locator('.task-list-container .submission-alert');
  await expect(banner).toContainText('字幕提交已人工暂停');
  await expect(banner).toContainText('56 个任务正在等待');
  await expect(banner.getByRole('button')).toHaveCount(0);

  status = { accepting: false, configured_accepting: true, reason_code: 'worker_submission_control_unavailable', waiting_tasks: 2 };
  await refresh();
  await expect(banner).toContainText('字幕提交因故障中断');
  await expect(banner).toContainText('2 个任务正在等待');

  status = { accepting: true, configured_accepting: true };
  await refresh();
  await expect(banner).toHaveCount(0);
});
