import React, { useCallback, useEffect, useState } from "react";
import ReactDOM from "react-dom/client";
import "antd/dist/reset.css";
import {
  Alert,
  Button,
  Card,
  Descriptions,
  Form,
  Input,
  Layout,
  Select,
  Space,
  Spin,
  Table,
  Tag,
  Tabs,
  Typography,
  message,
} from "antd";

const { Header, Content } = Layout;
const { Title, Text } = Typography;

const STATUS_COLOR = {
  ready: "green",
  registered: "default",
  snapshot_only: "blue",
  upgrade_required: "orange",
  maintenance: "gold",
  unavailable: "red",
};

async function apiGet(path) {
  const res = await fetch(path, { credentials: "same-origin" });
  if (res.status === 401) {
    const err = new Error("unauthorized");
    err.status = 401;
    throw err;
  }
  if (res.status === 409) {
    const body = await res.json().catch(() => ({}));
    const err = new Error(body.message || "stale_page");
    err.status = 409;
    throw err;
  }
  if (!res.ok) {
    const body = await res.text();
    throw new Error(`HTTP ${res.status}: ${body}`);
  }
  return res.json();
}

function fmtTime(v) {
  if (!v) return "—";
  return v;
}

function taskCountsText(p) {
  if (p.tasks_total === undefined || p.tasks_total === null) return "—";
  const c = p.task_counts || {};
  return `进行中 ${c.in_progress || 0} / 已完成 ${c.done || 0} / 共 ${p.tasks_total}`;
}

function LoginView({ onLoggedIn }) {
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState("");
  const submit = async (values) => {
    setLoading(true);
    setError("");
    try {
      const res = await fetch("/admin/v1/session", {
        method: "POST",
        credentials: "same-origin",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(values),
      });
      if (!res.ok) {
        const body = await res.json().catch(() => ({}));
        setError(body.error || `登录失败 (${res.status})`);
        return;
      }
      onLoggedIn(await res.json());
    } catch (e) {
      setError(String(e));
    } finally {
      setLoading(false);
    }
  };
  return (
    <Layout style={{ minHeight: "100vh" }}>
      <Content style={{ display: "flex", alignItems: "center", justifyContent: "center" }}>
        <Card title="AIPM Server 管理员登录" style={{ width: 380 }}>
          {error && <Alert type="error" message={error} style={{ marginBottom: 12 }} />}
          <Form layout="vertical" onFinish={submit}>
            <Form.Item name="username" label="用户名" rules={[{ required: true }]}>
              <Input autoComplete="username" />
            </Form.Item>
            <Form.Item name="password" label="密码" rules={[{ required: true }]}>
              <Input.Password autoComplete="current-password" />
            </Form.Item>
            <Button type="primary" htmlType="submit" loading={loading} block>
              登录
            </Button>
          </Form>
        </Card>
      </Content>
    </Layout>
  );
}

function ProjectDetail({ projectId, onBack, canEditTasks }) {
  const [overview, setOverview] = useState(null);
  const [tasks, setTasks] = useState({ items: [], has_more: false, next_cursor: "" });
  const [commits, setCommits] = useState({ items: [], has_more: false, next_cursor: "" });
  const [statusFilter, setStatusFilter] = useState("");
  const [error, setError] = useState("");
  const [loading, setLoading] = useState(false);

  const loadOverview = useCallback(async () => {
    try {
      setOverview(await apiGet(`/admin/v1/projects/${encodeURIComponent(projectId)}/overview`));
    } catch (e) {
      setError(String(e.message || e));
    }
  }, [projectId]);

  const loadTasks = useCallback(
    async (cursor = "") => {
      try {
        const q = new URLSearchParams();
        if (statusFilter) q.set("status", statusFilter);
        if (cursor) q.set("cursor", cursor);
        const data = await apiGet(`/admin/v1/projects/${encodeURIComponent(projectId)}/tasks?${q}`);
        setTasks((prev) => ({
          items: cursor ? [...prev.items, ...(data.items || [])] : data.items || [],
          has_more: data.has_more,
          next_cursor: data.next_cursor,
        }));
      } catch (e) {
        if (e.status === 409) message.warning("数据版本已变化，请点击刷新");
        else setError(String(e.message || e));
      }
    },
    [projectId, statusFilter]
  );

  const loadCommits = useCallback(
    async (cursor = "") => {
      try {
        const q = new URLSearchParams();
        if (cursor) q.set("cursor", cursor);
        const data = await apiGet(`/admin/v1/projects/${encodeURIComponent(projectId)}/commits?${q}`);
        setCommits((prev) => ({
          items: cursor ? [...prev.items, ...(data.items || [])] : data.items || [],
          has_more: data.has_more,
          next_cursor: data.next_cursor,
        }));
      } catch (e) {
        if (e.status === 409) message.warning("数据版本已变化，请点击刷新");
        else setError(String(e.message || e));
      }
    },
    [projectId]
  );

  const refresh = useCallback(async () => {
    setLoading(true);
    setError("");
    await loadOverview();
    await Promise.all([loadTasks(), loadCommits()]);
    setLoading(false);
  }, [loadOverview, loadTasks, loadCommits]);

  useEffect(() => {
    refresh();
  }, [refresh]);

  const updateTaskStatus = async (task, status) => {
    setLoading(true);
    setError("");
    try {
      const res = await fetch(
        `/admin/v1/projects/${encodeURIComponent(projectId)}/tasks/${encodeURIComponent(task.id)}/status`,
        {
          method: "PATCH",
          credentials: "same-origin",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ status }),
        }
      );
      if (!res.ok) {
        const body = await res.json().catch(() => ({}));
        throw new Error(body.error || `HTTP ${res.status}`);
      }
      message.success("状态已更新");
      await refresh();
    } catch (e) {
      message.error(String(e.message || e));
      setLoading(false);
    }
  };

  const p = overview?.project;
  const taskColumns = [
    { title: "ID", dataIndex: "id", width: 220 },
    { title: "标题", dataIndex: "title" },
    {
      title: "状态",
      dataIndex: "status",
      width: 150,
      render: (v, t) =>
        canEditTasks && v !== "done" ? (
          <Select
            size="small"
            value={v}
            style={{ width: 120 }}
            onChange={(next) => updateTaskStatus(t, next)}
            options={[
              { value: "todo", label: "todo" },
              { value: "in_progress", label: "in_progress" },
              { value: "blocked", label: "blocked" },
            ]}
          />
        ) : (
          <Tag color={v === "done" ? "green" : "blue"}>{v}</Tag>
        ),
    },
    { title: "优先级", dataIndex: "priority", width: 90 },
    { title: "提交数", dataIndex: "commit_count", width: 80 },
    { title: "更新时间", dataIndex: "updated_at", width: 220 },
  ];
  const commitColumns = [
    { title: "提交", dataIndex: "title" },
    { title: "SHA", dataIndex: "commit_hash", width: 140, render: (v) => (v ? v.slice(0, 12) : "—") },
    { title: "审查", dataIndex: "review_status", width: 100 },
    { title: "测试", dataIndex: "test_status", width: 100 },
    { title: "关联任务", dataIndex: "task_ids", width: 200, render: (v) => (v || []).join(", ") || "—" },
    { title: "更新时间", dataIndex: "updated_at", width: 220 },
  ];

  return (
    <Space direction="vertical" size="large" style={{ width: "100%" }}>
      <Space>
        <Button onClick={onBack}>返回项目列表</Button>
        <Button onClick={refresh} loading={loading}>
          刷新
        </Button>
      </Space>
      {error && <Alert type="error" message={error} />}
      {p && (
        <Card title={`${p.name || p.project_id}`}>
          <Descriptions column={3} size="small" bordered>
            <Descriptions.Item label="状态">
              <Tag color={STATUS_COLOR[p.status]}>{p.status}</Tag>
            </Descriptions.Item>
            <Descriptions.Item label="任务">{taskCountsText(p)}</Descriptions.Item>
            <Descriptions.Item label="提交数">{p.commits_count ?? "—"}</Descriptions.Item>
            <Descriptions.Item label="baseline_seq / head_seq / epoch">
              {p.baseline_seq ?? "—"} / {p.head_seq ?? "—"} / {p.baseline_epoch ?? "—"}
            </Descriptions.Item>
            <Descriptions.Item label="实例代次">{p.instance_generation}</Descriptions.Item>
            <Descriptions.Item label="服务端最后收到变化">{fmtTime(p.last_change_received_at)}</Descriptions.Item>
            <Descriptions.Item label="读取时间">{p.read_at}</Descriptions.Item>
            <Descriptions.Item label="项目 ID" span={2}>
              {p.project_id}
            </Descriptions.Item>
          </Descriptions>
          {p.error && <Alert type="warning" message={p.error} style={{ marginTop: 12 }} />}
          {p.status !== "ready" && (
            <Alert
              type="info"
              style={{ marginTop: 12 }}
              message={`项目当前为 ${p.status}：任务/提交数据未同步或不可读，不显示为 0。`}
            />
          )}
        </Card>
      )}
      {overview?.device_reports && (
        <Card title="设备同步状态">
          <Table
            rowKey="device_id"
            pagination={false}
            dataSource={overview.device_reports}
            columns={[
              { title: "设备", dataIndex: "device_name", render: (v, r) => v || r.device_id },
              { title: "cursor", dataIndex: "cursor" },
              { title: "待推送", dataIndex: "outbox_count" },
              { title: "冲突", dataIndex: "conflict_count" },
              { title: "最近成功", dataIndex: "last_success_at" },
              { title: "错误", dataIndex: "error_class", render: (v) => v || "—" },
              {
                title: "服务端收到",
                dataIndex: "received_at",
                render: (v, r) => (r.stale ? <Tag color="orange">{v} (最近未报告)</Tag> : v),
              },
            ]}
          />
        </Card>
      )}
      {p?.status === "ready" && (
        <Card>
          <Tabs
            items={[
              {
                key: "tasks",
                label: `任务 (${tasks.items.length})`,
                children: (
                  <>
                    <Space style={{ marginBottom: 12 }}>
                      <Input.Search
                        allowClear
                        placeholder="按状态筛选（如 done / in_progress）"
                        onSearch={(v) => setStatusFilter(v.trim())}
                        style={{ width: 280 }}
                      />
                    </Space>
                    <Table
                      rowKey="id"
                      size="small"
                      pagination={false}
                      dataSource={tasks.items}
                      columns={taskColumns}
                    />
                    {tasks.has_more && (
                      <Button style={{ marginTop: 12 }} onClick={() => loadTasks(tasks.next_cursor)}>
                        加载更多
                      </Button>
                    )}
                  </>
                ),
              },
              {
                key: "commits",
                label: `提交 (${commits.items.length})`,
                children: (
                  <>
                    <Table
                      rowKey="id"
                      size="small"
                      pagination={false}
                      dataSource={commits.items}
                      columns={commitColumns}
                    />
                    {commits.has_more && (
                      <Button style={{ marginTop: 12 }} onClick={() => loadCommits(commits.next_cursor)}>
                        加载更多
                      </Button>
                    )}
                  </>
                ),
              },
            ]}
          />
        </Card>
      )}
    </Space>
  );
}

function AdminApp() {
  const [booting, setBooting] = useState(true);
  const [session, setSession] = useState(null);
  const [projects, setProjects] = useState([]);
  const [selected, setSelected] = useState(null);
  const [error, setError] = useState("");

  const loadProjects = useCallback(async () => {
    try {
      const data = await apiGet("/admin/v1/projects");
      setProjects(data.projects || []);
      setError("");
    } catch (e) {
      if (e.status === 401) setSession(null);
      else setError(String(e.message || e));
    }
  }, []);

  useEffect(() => {
    (async () => {
      try {
        const s = await apiGet("/admin/v1/session");
        setSession(s);
        await loadProjects();
      } catch (e) {
        if (e.status !== 401) setError(String(e.message || e));
      } finally {
        setBooting(false);
      }
    })();
  }, [loadProjects]);

  const logout = async () => {
    await fetch("/admin/v1/session", { method: "DELETE", credentials: "same-origin" });
    setSession(null);
    setProjects([]);
    setSelected(null);
  };

  if (booting) {
    return (
      <div style={{ display: "flex", justifyContent: "center", paddingTop: 120 }}>
        <Spin />
      </div>
    );
  }
  if (!session) {
    return (
      <LoginView
        onLoggedIn={async (s) => {
          setSession(s);
          await loadProjects();
        }}
      />
    );
  }

  const columns = [
    {
      title: "项目",
      dataIndex: "name",
      render: (v, r) => (
        <a onClick={() => setSelected(r.project_id)}>
          {v || r.project_id}
          <Text type="secondary" style={{ marginLeft: 8 }}>
            {r.project_id}
          </Text>
        </a>
      ),
    },
    {
      title: "状态",
      dataIndex: "status",
      render: (v) => <Tag color={STATUS_COLOR[v] || "default"}>{v}</Tag>,
    },
    { title: "任务", render: (_, r) => taskCountsText(r) },
    { title: "提交", dataIndex: "commits_count", render: (v) => (v === undefined || v === null ? "—" : v) },
    { title: "head_seq / epoch", render: (_, r) => `${r.head_seq ?? "—"} / ${r.baseline_epoch ?? "—"}` },
    { title: "最后收到变化", dataIndex: "last_change_received_at", render: fmtTime },
  ];

  return (
    <Layout style={{ minHeight: "100vh" }}>
      <Header style={{ display: "flex", alignItems: "center", justifyContent: "space-between" }}>
        <Title level={4} style={{ color: "#fff", margin: 0 }}>
          AIPM Server 项目管理看板
        </Title>
        <Space>
          <Text style={{ color: "#fff" }}>
            {session.username} · {session.server_id} · gen {session.instance_generation}
          </Text>
          <Button onClick={logout}>退出登录</Button>
        </Space>
      </Header>
      <Content style={{ padding: 24 }}>
        {error && <Alert type="error" message={error} style={{ marginBottom: 16 }} />}
        {selected ? (
          <ProjectDetail
            projectId={selected}
            canEditTasks={(session.capabilities || []).includes("task.status.update")}
            onBack={() => { setSelected(null); loadProjects(); }}
          />
        ) : (
          <Card
            title="已注册项目"
            extra={
              <Button onClick={loadProjects} loading={false}>
                刷新
              </Button>
            }
          >
            <Table rowKey="project_id" dataSource={projects} columns={columns} pagination={false} />
          </Card>
        )}
      </Content>
    </Layout>
  );
}

ReactDOM.createRoot(document.getElementById("root")).render(
  <React.StrictMode>
    <AdminApp />
  </React.StrictMode>
);
