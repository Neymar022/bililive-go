import { renderToStaticMarkup } from 'react-dom/server';
import PipelineTaskList from './index';

jest.mock('antd', () => {
  const content = ({ children }: { children: React.ReactNode }) => children;
  return {
    Alert: ({ message, description }: { message: string; description: string }) => message + description,
    Typography: { Text: content }, Collapse: {}, Row: content, Col: content, Space: content, Button: content,
  };
});

test('停提保存失败时提示重新保存并避免重启', () => {
  const page = new PipelineTaskList({});
  page.state.submissions = { accepting: false, reason_code: 'worker_submissions_pause_unsaved', waiting_tasks: 2 };
  const html = renderToStaticMarkup(page.renderSubmissionNotice()!);
  expect(html).toContain('重新保存');
  expect(html).toContain('不要重启');
  expect(html).toContain('2 个任务正在等待');
  expect(html).not.toContain('排除后重启');
});

test('仅失败任务在详情中显示任务失败', () => {
  const page = new PipelineTaskList({});
  for (const status of ['pending', 'running', 'completed', 'cancelled', 'failed'] as const) {
    const task = {
      id: 1, status, current_stage: 0, total_stages: 1, progress: 0, can_retry: false,
      record_info: { live_id: '', platform: '', host_name: '', room_name: '', start_time: '' },
      initial_files: [], current_files: [], stage_results: [], pipeline_config: { stages: [] },
      created_at: '2026-12-30T09:00:00Z', error_message: '处理说明',
    };
    const html = renderToStaticMarkup(page.renderTaskDetail(task, status));
    expect(html.includes('任务失败')).toBe(status === 'failed');
    if (status === 'failed' || status === 'pending') expect(html).toContain('处理说明');
  }
});
