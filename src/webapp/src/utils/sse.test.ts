import { subscribeSSE, unsubscribeSSE } from './sse';

test('共享连接耗尽重试后打开任务页会恢复通知', () => {
  const original = window.EventSource;
  const sources: EventSource[] = [];
  jest.useFakeTimers();
  window.EventSource = jest.fn().mockImplementation(() => {
    const source = { addEventListener: jest.fn(), close: jest.fn() } as unknown as EventSource;
    sources.push(source);
    return source;
  }) as unknown as typeof EventSource;
  const banner = subscribeSSE('*', 'update_available', jest.fn());
  let tasks = '';
  try {
    // 首次连接和后续十轮重试全部失败，模拟长时间断网。
    for (let i = 0; i < 11; i++) {
      sources[i].onerror!(new Event('error'));
      jest.runOnlyPendingTimers();
    }
    expect(sources).toHaveLength(11);
    tasks = subscribeSSE('*', 'pipeline_task_update', jest.fn());
    expect(sources).toHaveLength(12);
    expect(window.EventSource).toHaveBeenLastCalledWith(expect.stringContaining('pipeline=id'));
    // 任务页的连续断线不应耗尽离开页面后普通订阅的重连次数。
    for (let i = 0; i < 11; i++) {
      sources[sources.length - 1].onerror!(new Event('error'));
      jest.runOnlyPendingTimers();
    }
    unsubscribeSSE(tasks);
    const before = sources.length;
    sources[before - 1].onerror!(new Event('error'));
    jest.runOnlyPendingTimers();
    expect(sources).toHaveLength(before + 1);
  } finally {
    unsubscribeSSE(tasks);
    unsubscribeSSE(banner);
    window.EventSource = original;
    jest.useRealTimers();
  }
});
