import React, { Component } from 'react';
import { Table, Button, Tag, Space, Progress, Tooltip, Card, Statistic, Row, Col, Modal, message, Badge, Collapse, Typography, Select, Alert, Steps } from 'antd';
import type { ColumnsType } from 'antd/es/table';
import {
  ReloadOutlined,
  PlayCircleOutlined,
  DeleteOutlined,
  CheckCircleOutlined,
  CloseCircleOutlined,
  ClockCircleOutlined,
  LoadingOutlined,
  ClearOutlined,
  StopOutlined
} from '@ant-design/icons';
import './index.css';
import { mediaDisplayTitle } from '../../utils/media-display';
import { subscribeSSE, unsubscribeSSE } from '../../utils/sse';

const { Text, Paragraph } = Typography;
const { Panel } = Collapse;

// Pipeline 状态
type PipelineStatus = 'pending' | 'running' | 'completed' | 'failed' | 'cancelled';

// 阶段状态
type StageStatus = 'pending' | 'running' | 'completed' | 'failed' | 'skipped';

// 文件信息
interface FileInfo {
  path: string;
  type: 'video' | 'cover' | 'other';
  source_path?: string;
}

// 录制信息
interface RecordInfo {
  live_id: string;
  platform: string;
  host_name: string;
  room_name: string;
  start_time: string;
}

// 阶段配置
interface StageConfig {
  name: string;
  enabled?: boolean;
  options?: Record<string, unknown>;
}

// 阶段结果
interface StageResult {
  stage_name: string;
  stage_index: number;
  status: StageStatus;
  input_files?: FileInfo[];
  output_files?: FileInfo[];
  started_at: string;
  completed_at?: string;
  commands?: string[];
  logs?: string;
  error_message?: string;
  repeat_count?: number;
  first_started_at?: string;
}

// Pipeline 任务
interface PipelineTask {
  id: number;
  status: PipelineStatus;
  record_info: RecordInfo;
  pipeline_config: {
    stages: StageConfig[];
  };
  initial_files: FileInfo[];
  current_files: FileInfo[];
  current_stage: number;
  total_stages: number;
  stage_results: StageResult[];
  progress: number;
  created_at: string;
  started_at?: string;
  completed_at?: string;
  error_message?: string;
  can_retry: boolean;
}

// 队列统计
interface PipelineStats {
  max_concurrent: number;
  running_count: number;
  pending_count: number;
  completed_count: number;
  failed_count: number;
  cancelled_count: number;
}

type TaskSummary = Pick<PipelineTask, 'id' | 'status' | 'current_stage' | 'progress' | 'started_at' | 'completed_at'> & {
  room_name: string;
  platform: string;
  stage_names: string[];
};

interface TaskPage {
  tasks: TaskSummary[];
  total: number;
  stats: PipelineStats;
}

// 字幕提交状态。停提由人工设置，故障阻断只影响本次运行。
interface SubmissionStatus {
  accepting: boolean;
  reason_code?: string;
  waiting_tasks?: number;
}

const submissionNotices: Record<string, { title: string; hint: string; type: 'warning' | 'error' }> = {
  worker_submissions_paused: {
    title: '字幕提交已人工暂停', hint: '恢复提交后会自动继续，无需重试。', type: 'warning',
  },
  worker_submissions_pause_unsaved: {
    title: '字幕提交已暂停，但设置未保存', hint: '请重新保存停提设置。保存成功前不要重启服务，否则会恢复提交。', type: 'error',
  },
  worker_submission_control_unavailable: {
    title: '字幕提交因故障中断', hint: '本机控制通道不可用，请查看服务日志，排除后重启服务。', type: 'error',
  },
  worker_submission_control_invalid: {
    title: '字幕提交设置已损坏', hint: '为避免误提交已停止处理，请查看服务日志并修复设置。', type: 'error',
  },
};

type StatusFilter = PipelineStatus | 'all';

interface PipelineTaskListState {
  tasks: TaskSummary[];
  stats: PipelineStats | null;
  submissions?: SubmissionStatus;
  loading: boolean;
  statusFilter: StatusFilter;
  // 仅记录已展开任务的详情版本，其他任务更新时无需重新下载日志。
  expanded: Map<number, number>;
  page: number;
  pageSize: number;
  total: number;
}

interface TaskDetailProps {
  id: number;
  revision: number;
  render: (task: PipelineTask) => React.ReactNode;
}

// 详情读取期间只标记有新版本，到达后再补读一次，避免频繁通知饿死慢请求。
class TaskDetail extends Component<TaskDetailProps, { task?: PipelineTask; failed: boolean }> {
  state: { task?: PipelineTask; failed: boolean } = { failed: false };
  private controller = new AbortController();
  private loading = false;

  componentDidMount() {
    this.load();
  }

  componentDidUpdate(prev: TaskDetailProps) {
    if (prev.revision !== this.props.revision) this.load();
  }

  componentWillUnmount() {
    this.controller.abort();
  }

  load = async () => {
    if (this.loading) return;
    this.loading = true;
    const { id, revision } = this.props;
    const { signal } = this.controller;
    try {
      const res = await fetch(`/api/pipeline/tasks/${id}`, { signal });
      if (!res.ok) throw new Error(String(res.status));
      const task = await res.json();
      if (!signal.aborted) this.setState({ task, failed: false });
    } catch (error) {
      if (!signal.aborted) this.setState({ failed: true });
    } finally {
      this.loading = false;
      if (!signal.aborted && revision !== this.props.revision) this.load();
    }
  };

  render() {
    const { failed, task } = this.state;
    if (failed) return <Button onClick={this.load}>任务详情读取失败，点击重试</Button>;
    return task ? this.props.render(task) : <Text>正在加载任务详情…</Text>;
  }
}

class PipelineTaskList extends Component<object, PipelineTaskListState> {
  private pollInterval?: ReturnType<typeof setInterval>;
  private refreshTimer?: ReturnType<typeof setTimeout>;
  private subscription?: string;
  private request?: AbortController;
  private changedDetails = new Set<number>();
  private mounted = false;

  state: PipelineTaskListState = {
    tasks: [], stats: null, loading: true, statusFilter: 'all', expanded: new Map(),
    page: 1, pageSize: 20, total: 0,
  };

  componentDidMount() {
    this.mounted = true;
    this.loadData();
    this.pollInterval = setInterval(() => {
      if (!this.request) return this.loadData();
      if (this.state.expanded.size) {
        this.state.expanded.forEach((_, id) => this.changedDetails.add(id));
        this.scheduleRefresh();
      }
    }, 30000);
    this.subscription = subscribeSSE('*', 'pipeline_task_update', ({ data }) => {
      if (this.state.expanded.has(data?.id)) this.changedDetails.add(data.id);
      this.scheduleRefresh();
    });
  }

  componentWillUnmount() {
    this.mounted = false;
    clearInterval(this.pollInterval);
    clearTimeout(this.refreshTimer);
    this.request?.abort();
    if (this.subscription) unsubscribeSSE(this.subscription);
  }

  // 事件可能同时改变排序、筛选结果和总数。合并连续通知，慢请求完成后再刷新。
  scheduleRefresh = () => {
    if (!this.mounted || this.refreshTimer) return;
    this.refreshTimer = setTimeout(() => {
      this.refreshTimer = undefined;
      if (this.request) return this.scheduleRefresh();
      const changed = this.changedDetails;
      this.changedDetails = new Set();
      this.fetchPage(changed);
    }, 150);
  };

  changePage = (page: number, pageSize = this.state.pageSize, statusFilter = this.state.statusFilter) => {
    this.request?.abort();
    this.setState({ page, pageSize, statusFilter, tasks: [], expanded: new Map(), loading: true }, this.loadData);
  };

  changeFilter = (filter: StatusFilter) => this.changePage(1, this.state.pageSize, filter);

  loadData = () => this.fetchPage();

  fetchPage = async (changed?: Set<number>) => {
    if (!this.mounted) return;
    this.request?.abort();
    const controller = new AbortController();
    this.request = controller;
    const { page, pageSize, statusFilter } = this.state;
    const params = new URLSearchParams({ limit: String(pageSize), offset: String((page - 1) * pageSize) });
    if (statusFilter !== 'all') params.set('status', statusFilter);
    this.fetchSubmissions(controller.signal);
    try {
      const res = await fetch(`/api/pipeline/tasks/page?${params}`, { signal: controller.signal });
      if (!res.ok) throw new Error(String(res.status));
      const data: TaskPage = await res.json();
      if (controller.signal.aborted) return;
      // 删除或状态变化后，原末页可能已不存在。
      const lastPage = Math.max(1, Math.ceil(data.total / pageSize));
      if (page > lastPage) {
        this.changePage(lastPage);
        return;
      }
      this.setState(prev => {
        const expanded = new Map<number, number>();
        for (const { id, status } of data.tasks) {
          const version = prev.expanded.get(id);
          if (version === undefined) continue;
          const statusChanged = prev.tasks.find(t => t.id === id)?.status !== status;
          expanded.set(id, !changed || changed.has(id) || statusChanged ? version + 1 : version);
        }
        return { ...data, loading: false, expanded };
      });
    } catch (error) {
      if (!controller.signal.aborted) {
        this.setState({ loading: false });
        message.error('任务列表读取失败，请刷新重试');
      }
    } finally {
      if (this.request === controller) this.request = undefined;
    }
  };

  // 状态读取失败不影响任务列表，保留上次结果。
  fetchSubmissions = async (signal: AbortSignal) => {
    try {
      const res = await fetch('/api/pipeline/worker-submissions', { signal });
      if (!res.ok) return;
      const submissions: SubmissionStatus = await res.json();
      if (!signal.aborted) this.setState({ submissions });
    } catch (error) {
      // 下次刷新时重试
    }
  };

  renderSubmissionNotice = () => {
    const { submissions } = this.state;
    if (!submissions || submissions.accepting !== false) return null;
    const notice = submissionNotices[submissions.reason_code || ''] || submissionNotices.worker_submission_control_unavailable;
    return (
      <Alert
        className="submission-alert"
        message={notice.title}
        description={`${submissions.waiting_tasks ?? 0} 个任务正在等待字幕处理。录制不受影响。${notice.hint}`}
        type={notice.type}
        showIcon
        style={{ marginBottom: 16 }}
      />
    );
  };

  handleCancel = async (taskId: number) => {
    try {
      const res = await fetch(`/api/pipeline/tasks/${taskId}/cancel`, { method: 'POST' });
      if (res.ok) {
        message.success('任务已取消');
        this.loadData();
      } else {
        message.error('取消失败');
      }
    } catch (error) {
      message.error('取消失败');
    }
  };

  handleRetry = async (taskId: number) => {
    try {
      const res = await fetch(`/api/pipeline/tasks/${taskId}/retry`, { method: 'POST' });
      if (res.ok) {
        message.success('任务已重新排队');
        this.loadData();
      } else {
        message.error('重试失败');
      }
    } catch (error) {
      message.error('重试失败');
    }
  };

  handleDelete = async (taskId: number) => {
    Modal.confirm({
      title: '确认删除',
      content: '确定要删除这个任务吗？',
      onOk: async () => {
        try {
          const res = await fetch(`/api/pipeline/tasks/${taskId}`, { method: 'DELETE' });
          if (res.ok) {
            message.success('任务已删除');
            this.loadData();
          } else {
            message.error('删除失败');
          }
        } catch (error) {
          message.error('删除失败');
        }
      },
    });
  };

  handleClearCompleted = async () => {
    Modal.confirm({
      title: '确认清除',
      content: '确定要清除所有已完成的任务记录吗？',
      onOk: async () => {
        try {
          const res = await fetch('/api/pipeline/tasks/clear-completed', { method: 'POST' });
          if (res.ok) {
            const data = await res.json();
            message.success(`已清除 ${data.deleted} 条已完成任务`);
            this.loadData();
          } else {
            message.error('清除失败');
          }
        } catch (error) {
          message.error('清除失败');
        }
      },
    });
  };

  getStageLabel = (stageName: string): string => {
    const labels: Record<string, string> = {
      'fix_flv': '修复FLV',
      'convert_mp4': '转换MP4',
      'extract_cover': '提取封面',
      'cloud_upload': '云盘上传',
      'custom_command': '自定义命令',
    };
    return labels[stageName] || stageName;
  };

  getStatusTag = (status: PipelineStatus) => {
    switch (status) {
      case 'pending':
        return <Tag icon={<ClockCircleOutlined />} color="default">等待中</Tag>;
      case 'running':
        return <Tag icon={<LoadingOutlined spin />} color="processing">运行中</Tag>;
      case 'completed':
        return <Tag icon={<CheckCircleOutlined />} color="success">已完成</Tag>;
      case 'failed':
        return <Tag icon={<CloseCircleOutlined />} color="error">失败</Tag>;
      case 'cancelled':
        return <Tag icon={<StopOutlined />} color="warning">已取消</Tag>;
      default:
        return <Tag>{status}</Tag>;
    }
  };

  getStageStatusIcon = (status: StageStatus) => {
    switch (status) {
      case 'pending':
        return <ClockCircleOutlined />;
      case 'running':
        return <LoadingOutlined spin />;
      case 'completed':
        return <CheckCircleOutlined style={{ color: '#52c41a' }} />;
      case 'failed':
        return <CloseCircleOutlined style={{ color: '#ff4d4f' }} />;
      case 'skipped':
        return <ClockCircleOutlined style={{ color: '#d9d9d9' }} />;
      default:
        return null;
    }
  };

  formatTime = (time: string | undefined): string => {
    if (!time) return '-';
    return new Date(time).toLocaleString('zh-CN');
  };

  formatFileName = (path: string): string => {
    if (!path) return '-';
    return mediaDisplayTitle(path);
  };

  formatDuration = (startTime: string | undefined, endTime: string | undefined): string => {
    if (!startTime) return '-';
    const start = new Date(startTime).getTime();
    const end = endTime ? new Date(endTime).getTime() : Date.now();
    const durationMs = end - start;

    if (durationMs < 0) return '-';

    const hours = Math.floor(durationMs / (1000 * 60 * 60));
    const minutes = Math.floor((durationMs % (1000 * 60 * 60)) / (1000 * 60));
    const seconds = Math.floor((durationMs % (1000 * 60)) / 1000);

    if (hours > 0) {
      return `${hours}小时${minutes}分钟`;
    } else if (minutes > 0) {
      return `${minutes}分钟${seconds}秒`;
    } else {
      return `${seconds}秒`;
    }
  };

  // 渲染阶段进度
  renderStageProgress = (task: PipelineTask) => {
    const stages = task.pipeline_config?.stages || [];
    const results = task.stage_results || [];

    if (stages.length === 0) {
      return <Text type="secondary">无阶段</Text>;
    }

    // 获取阶段状态
    const getStageStatus = (index: number): 'wait' | 'process' | 'finish' | 'error' => {
      const result = results.find(r => r.stage_index === index);
      if (!result) {
        if (index < task.current_stage) return 'finish';
        if (index === task.current_stage && task.status === 'running') return 'process';
        return 'wait';
      }
      switch (result.status) {
        case 'completed':
          return 'finish';
        case 'running':
          return 'process';
        case 'failed':
          return 'error';
        default:
          return 'wait';
      }
    };

    const items = stages.filter(s => s.enabled !== false).map((stage, index) => ({
      key: index,
      title: this.getStageLabel(stage.name),
      status: getStageStatus(index),
    }));

    return (
      <Steps size="small" current={task.current_stage} items={items} />
    );
  };

  // 渲染文件列表
  renderFileList = (files: FileInfo[], title: string) => {
    if (!files || files.length === 0) return null;

    return (
      <div style={{ marginBottom: 8 }}>
        <Text strong>{title}：</Text>
        {files.length === 1 ? (
          <Tooltip title={files[0].path}>
            <Text copyable={{ text: files[0].path }}>
              {this.formatFileName(files[0].path)}
            </Text>
          </Tooltip>
        ) : (
          <div style={{ marginTop: 4, paddingLeft: 12 }}>
            {files.map((file, index) => (
              <div key={index} style={{ marginBottom: 2 }}>
                <Text type="secondary">{index + 1}. </Text>
                <Tooltip title={file.path}>
                  <Text copyable={{ text: file.path }}>
                    {this.formatFileName(file.path)}
                  </Text>
                </Tooltip>
                {file.type !== 'video' && (
                  <Tag style={{ marginLeft: 4 }}>
                    {file.type === 'cover' ? '封面' : file.type}
                  </Tag>
                )}
              </div>
            ))}
          </div>
        )}
      </div>
    );
  };

  // 渲染阶段详情
  renderStageResults = (task: PipelineTask) => {
    const results = task.stage_results || [];
    if (results.length === 0) return null;

    return (
      <Collapse size="small" style={{ marginTop: 12 }}>
        {results.map((result, index) => (
          <Panel
            header={
              <Space>
                {this.getStageStatusIcon(result.status)}
                <Text>{this.getStageLabel(result.stage_name)}</Text>
                {result.status === 'failed' && (
                  <Text type="danger">失败</Text>
                )}
                {(result.repeat_count ?? 0) > 1 && (
                  <Text type="secondary">
                    共重试 {result.repeat_count} 次，{this.formatTime(result.first_started_at)} 至 {this.formatTime(result.completed_at)}
                  </Text>
                )}
              </Space>
            }
            key={index}
          >
            {this.renderFileList(result.input_files || [], '输入文件')}
            {this.renderFileList(result.output_files || [], '输出文件')}
            {result.error_message && (
              <Alert
                message="错误信息"
                description={result.error_message}
                type="error"
                style={{ marginBottom: 8 }}
              />
            )}
            {result.commands && result.commands.length > 0 && (
              <div style={{ marginBottom: 8 }}>
                <Text strong>执行命令：</Text>
                {result.commands.map((cmd, idx) => (
                  <Paragraph
                    key={idx}
                    code
                    copyable
                    style={{ fontSize: 12, marginBottom: 4, wordBreak: 'break-all' }}
                  >
                    {cmd}
                  </Paragraph>
                ))}
              </div>
            )}
            {result.logs && (
              <div>
                <Text strong>执行日志：</Text>
                <Paragraph
                  style={{
                    whiteSpace: 'pre-wrap',
                    background: '#f5f5f5',
                    padding: 8,
                    borderRadius: 4,
                    fontSize: 12,
                    maxHeight: 200,
                    overflow: 'auto',
                  }}
                >
                  {result.logs}
                </Paragraph>
              </div>
            )}
          </Panel>
        ))}
      </Collapse>
    );
  };

  // 渲染任务详情（展开行）
  renderTaskDetail = (task: PipelineTask, status: PipelineStatus) => {
    return (
      <div style={{ padding: '16px 20px', background: '#fafafa' }}>
        <Row gutter={[16, 16]}>
          <Col span={24}>
            {/* 阶段进度 */}
            <div style={{ marginBottom: 16 }}>
              <Text strong style={{ marginBottom: 8, display: 'block' }}>处理进度：</Text>
              {this.renderStageProgress(task)}
            </div>
          </Col>
          <Col span={12}>
            <Space direction="vertical" style={{ width: '100%' }}>
              {this.renderFileList(task.initial_files, '输入文件')}
              {this.renderFileList(task.current_files, '当前/输出文件')}
              {task.record_info && (
                <div>
                  <Text strong>直播间：</Text>
                  <Text>
                    {task.record_info.room_name} ({task.record_info.host_name} - {task.record_info.platform})
                  </Text>
                </div>
              )}
              <div>
                <Text strong>创建时间：</Text>
                <Text>{this.formatTime(task.created_at)}</Text>
              </div>
            </Space>
          </Col>
          <Col span={12}>
            <Space direction="vertical" style={{ width: '100%' }}>
              {task.status === 'pending' && task.error_message && (
                <Text type="secondary">{task.error_message}</Text>
              )}
              {task.status === 'failed' && task.error_message && (
                <Alert
                  message="任务失败"
                  description={task.error_message}
                  type="error"
                />
              )}
            </Space>
          </Col>
        </Row>

        {/* 阶段详情 */}
        {this.renderStageResults(task)}

        {/* 摘要与详情不同步时保留日志，避免用户按旧状态操作任务。 */}
        {task.status !== status ? <Text>任务状态已变化，请刷新后操作</Text> : (
          <div style={{ marginTop: 16, borderTop: '1px solid #e8e8e8', paddingTop: 12 }}>
            <Space>
              {task.status === 'running' && (
                <Button danger icon={<StopOutlined />} onClick={() => this.handleCancel(task.id)}>
                  取消任务
                </Button>
              )}
              {(task.status === 'failed' || task.status === 'cancelled') && task.can_retry && (
                <Button icon={<PlayCircleOutlined />} onClick={() => this.handleRetry(task.id)}>
                  重新执行
                </Button>
              )}
              {task.status !== 'running' && (
                <Button danger icon={<DeleteOutlined />} onClick={() => this.handleDelete(task.id)}>
                  删除任务
                </Button>
              )}
            </Space>
          </div>
        )}
      </div>
    );
  };

  render() {
    const { stats, tasks, loading, statusFilter, expanded, total, page, pageSize } = this.state;

    const columns: ColumnsType<TaskSummary> = [
      {
        title: '开始时间',
        dataIndex: 'started_at',
        key: 'started_at',
        width: 160,
        render: (time: string) => this.formatTime(time),
      },
      {
        title: '状态',
        dataIndex: 'status',
        key: 'status',
        width: 100,
        render: (status: PipelineStatus) => this.getStatusTag(status),
      },
      {
        title: '直播间',
        key: 'room',
        width: 200,
        render: (_, record: TaskSummary) => (
          <span>
            {record.room_name || '-'}
            {record.platform && (
              <Tag style={{ marginLeft: 4 }}>{record.platform}</Tag>
            )}
          </span>
        ),
      },
      {
        title: '阶段',
        key: 'stages',
        width: 150,
        render: (_, record: TaskSummary) => {
          const stages = record.stage_names;
          return (
            <span>
              {record.current_stage + 1}/{stages.length}
              {stages.length > 0 && (
                <Text type="secondary" style={{ marginLeft: 4 }}>
                  ({this.getStageLabel(stages[Math.min(record.current_stage, stages.length - 1)])})
                </Text>
              )}
            </span>
          );
        },
      },
      {
        title: '进度',
        dataIndex: 'progress',
        key: 'progress',
        width: 120,
        render: (progress: number, record: TaskSummary) => (
          record.status === 'running' ? (
            <Progress percent={progress} size="small" />
          ) : record.status === 'completed' ? (
            <Progress percent={100} size="small" status="success" />
          ) : record.status === 'failed' ? (
            <Progress percent={progress || 0} size="small" status="exception" />
          ) : null
        ),
      },
      {
        title: '耗时',
        key: 'duration',
        width: 100,
        render: (_: unknown, record: TaskSummary) => (
          record.started_at ? this.formatDuration(record.started_at, record.completed_at) : '-'
        ),
      },
      {
        title: '完成时间',
        dataIndex: 'completed_at',
        key: 'completed_at',
        width: 160,
        render: (time: string) => this.formatTime(time),
      },
    ];

    return (
      <div className="task-list-container">
        {/* 统计卡片 */}
        {stats && (
          <Row gutter={16} style={{ marginBottom: 16 }}>
            <Col span={4}>
              <Card size="small">
                <Statistic
                  title="最大并发"
                  value={stats.max_concurrent}
                />
              </Card>
            </Col>
            <Col span={4}>
              <Card size="small" onClick={() => this.changeFilter('running')} style={{ cursor: 'pointer' }}>
                <Statistic
                  title={<Badge status="processing" text="运行中" />}
                  value={stats.running_count}
                  valueStyle={{ color: '#1890ff' }}
                />
              </Card>
            </Col>
            <Col span={4}>
              <Card size="small" onClick={() => this.changeFilter('pending')} style={{ cursor: 'pointer' }}>
                <Statistic
                  title={<Badge status="default" text="等待中" />}
                  value={stats.pending_count}
                />
              </Card>
            </Col>
            <Col span={4}>
              <Card size="small" onClick={() => this.changeFilter('completed')} style={{ cursor: 'pointer' }}>
                <Statistic
                  title={<Badge status="success" text="已完成" />}
                  value={stats.completed_count}
                  valueStyle={{ color: '#52c41a' }}
                />
              </Card>
            </Col>
            <Col span={4}>
              <Card size="small" onClick={() => this.changeFilter('failed')} style={{ cursor: 'pointer' }}>
                <Statistic
                  title={<Badge status="error" text="失败" />}
                  value={stats.failed_count}
                  valueStyle={{ color: '#ff4d4f' }}
                />
              </Card>
            </Col>
            <Col span={4}>
              <Card size="small" onClick={() => this.changeFilter('all')} style={{ cursor: 'pointer' }}>
                <Statistic
                  title="全部"
                  value={stats.running_count + stats.pending_count + stats.completed_count + stats.failed_count + stats.cancelled_count}
                />
              </Card>
            </Col>
          </Row>
        )}

        {this.renderSubmissionNotice()}

        {/* 失败任务醒目提示 */}
        {stats && stats.failed_count > 0 && (
          <Alert
            message={`有 ${stats.failed_count} 个任务执行失败`}
            description="点击查看失败任务按钮可以查看详情并选择重新执行"
            type="error"
            showIcon
            icon={<CloseCircleOutlined />}
            style={{ marginBottom: 16 }}
            action={
              <Button
                size="small"
                danger
                onClick={() => this.changeFilter('failed')}
              >
                查看失败任务
              </Button>
            }
          />
        )}

        {/* 工具栏 */}
        <div style={{ marginBottom: 16, display: 'flex', justifyContent: 'space-between', alignItems: 'center' }}>
          <Space>
            <span>状态筛选:</span>
            <Select
              value={statusFilter}
              onChange={(v) => this.changeFilter(v)}
              style={{ width: 100 }}
              options={[
                { value: 'all', label: '全部' },
                { value: 'running', label: '运行中' },
                { value: 'pending', label: '等待中' },
                { value: 'completed', label: '已完成' },
                { value: 'failed', label: '失败' },
                { value: 'cancelled', label: '已取消' },
              ]}
            />
          </Space>
          <Space>
            {stats && stats.completed_count > 0 && (
              <Button
                icon={<ClearOutlined />}
                onClick={this.handleClearCompleted}
              >
                清除已完成 ({stats.completed_count})
              </Button>
            )}
            <Button
              icon={<ReloadOutlined />}
              onClick={this.loadData}
              loading={loading}
            >
              刷新
            </Button>
          </Space>
        </div>

        {/* 任务列表 */}
        <Table
          columns={columns}
          dataSource={tasks}
          rowKey="id"
          size="small"
          expandable={{
            expandedRowRender: (record, _, __, open) => open && (
              <TaskDetail
                key={record.id}
                id={record.id}
                revision={expanded.get(record.id) ?? 0}
                render={task => this.renderTaskDetail(task, record.status)}
              />
            ),
            expandedRowKeys: Array.from(expanded.keys()),
            expandRowByClick: true,
            expandIcon: () => null,
            onExpand: (open, record) => {
              this.setState(prev => {
                const expanded = new Map(prev.expanded);
                if (open) expanded.set(record.id, 0);
                else expanded.delete(record.id);
                return { expanded };
              });
            },
          }}
          onRow={() => ({ style: { cursor: 'pointer' } })}
          pagination={{
            current: page,
            pageSize,
            total,
            onChange: (next, size) => this.changePage(size === pageSize ? next : 1, size),
            showSizeChanger: true,
            showQuickJumper: true,
            showTotal: (total) => `共 ${total} 条`,
          }}
          loading={loading}
        />
      </div>
    );
  }
}

export default PipelineTaskList;
