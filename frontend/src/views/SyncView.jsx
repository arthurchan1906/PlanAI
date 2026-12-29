import { useCallback, useEffect, useState } from "react";
import {
  Alert,
  App as AntdApp,
  Button,
  Card,
  Col,
  Collapse,
  Descriptions,
  Form,
  Input,
  Modal,
  Popconfirm,
  Row,
  Select,
  Space,
  Statistic,
  Steps,
  Table,
  Tag,
  Typography,
} from "antd";
import {
  CloudUploadOutlined,
  LinkOutlined,
  ReloadOutlined,
  SyncOutlined,
  ThunderboltOutlined,
  WarningOutlined,
} from "@ant-design/icons";
import { api } from "../utils/api";

const { Title, Text, Paragraph } = Typography;

function errMsg(e) {
  const raw = String(e?.message || e || "");
  try {
    const j = JSON.parse(raw);
    if (j?.error) return j.error;
  } catch { /* not json */ }
  return raw;
}

function fmtBytes(n) {
  if (!n) return "0";
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
  return `${(n / 1024 / 1024).toFixed(2)} MB`;
}

function shortJSON(s, max = 160) {
  if (!s) return "—";
  const str = typeof s === "string" ? s : JSON.stringify(s);
  return str.length > max ? str.slice(0, max) + "…" : str;
}

function parseFields(note) {
  if (!note) return [];
  try {
    const arr = JSON.parse(note);
    if (Array.isArray(arr)) return arr.filter(x => typeof x === "string");
  } catch { /* plain text */ }
  return [];
}

function codeBlock(cmd) {
  return (
    <pre style={{
      background: "#0f172a", color: "#e2e8f0", padding: "10px 12px", borderRadius: 6,
      fontSize: 12, overflowX: "auto", margin: "6px 0 12px",
    }}>
      {cmd}
    </pre>
  );
}

export default function SyncView() {
  const { message } = AntdApp.useApp();
  const [loading, setLoading] = useState(false);
  const [busy, setBusy] = useState("");
  const [status, setStatus] = useState(null);
  const [loadError, setLoadError] = useState("");
  const [enableForm] = Form.useForm();
  const [bindForm] = Form.useForm();

  const [enablePreview, setEnablePreview] = useState(null); // {preview, values}
  const [bindConfirm, setBindConfirm] = useState(null);     // {confirm, values}
  const [selectModal, setSelectModal] = useState(null);     // {conflict, fields, choices}
  const [rebaselineResult, setRebaselineResult] = useState(null);
  const [newToken, setNewToken] = useState("");
  const [newTokenPass, setNewTokenPass] = useState("");

  const load = useCallback(async () => {
    setLoading(true);
    setLoadError("");
    try {
      const d = await api("/pmai/sync/status");
      setStatus(d);
      const cfg = d?.config || {};
      // Prefill forms with current values without clobbering what the user typed.
      const curEnable = enableForm.getFieldsValue();
      enableForm.setFieldsValue({
        server_url: curEnable.server_url || cfg.server_url || "",
        project_id: curEnable.project_id || "",
        name: curEnable.name || "",
      });
      const curBind = bindForm.getFieldsValue();
      bindForm.setFieldsValue({
        server_url: curBind.server_url || cfg.server_url || "",
        project_id: curBind.project_id || cfg.project_id || "",
        device_id: curBind.device_id || "",
      });
    } catch (e) {
      setLoadError(errMsg(e));
    }
    setLoading(false);
  }, [enableForm, bindForm]);

  useEffect(() => { load(); }, [load]);

  const cfg = status?.config || {};
  const local = status?.local || {};
  const remote = status?.remote || null;
  const conflicts = status?.conflicts || [];
  const enabled = !!cfg.enabled;

  // ── 主设备：启用同步（先预览 → 确认） ───────────────────────────
  async function handleEnablePreview() {
    let values;
    try { values = await enableForm.validateFields(); } catch { return; }
    setBusy("enable");
    try {
      const d = await api("/pmai/sync/enable", {
        method: "POST",
        body: JSON.stringify({ ...values, yes: false }),
      });
      if (d?.requires_confirm) {
        setEnablePreview({ preview: d.preview, values });
      }
    } catch (e) {
      message.error(errMsg(e));
    }
    setBusy("");
  }

  async function handleEnableConfirm() {
    if (!enablePreview) return;
    setBusy("enable-confirm");
    try {
      const d = await api("/pmai/sync/enable", {
        method: "POST",
        body: JSON.stringify({ ...enablePreview.values, yes: true }),
      });
      message.success(`同步已启用，项目 ID: ${d.project_id || cfg.project_id}`);
      setEnablePreview(null);
      await load();
    } catch (e) {
      message.error(errMsg(e));
    }
    setBusy("");
  }

  // ── 其他设备：绑定（需要确认时弹窗） ────────────────────────────
  async function handleBindRequest(yesOverride) {
    let values;
    try { values = await bindForm.validateFields(); } catch { return; }
    setBusy("bind");
    try {
      const payload = { ...values, yes: !!yesOverride, discard_local: yesOverride === "discard" };
      const d = await api("/pmai/sync/bind", {
        method: "POST",
        body: JSON.stringify(payload),
      });
      if (d?.requires_confirm) {
        setBindConfirm({ confirm: d.confirm, values });
      } else {
        message.success("绑定完成，后台同步已启动");
        setBindConfirm(null);
        await load();
      }
    } catch (e) {
      message.error(errMsg(e));
    }
    setBusy("");
  }

  async function handleBindConfirm(deleteLocal) {
    if (!bindConfirm) return;
    setBusy("bind-confirm");
    try {
      const d = await api("/pmai/sync/bind", {
        method: "POST",
        body: JSON.stringify({
          ...bindConfirm.values,
          yes: true,
          discard_local: !!deleteLocal,
        }),
      });
      if (d?.ok) {
        message.success(deleteLocal ? "已硬删除本地库并绑定远端基线" : "已归档本地库并绑定远端基线（本地数据已保留/重放）");
        setBindConfirm(null);
        await load();
      }
    } catch (e) {
      message.error(errMsg(e));
    }
    setBusy("");
  }

  async function handleDisable() {
    setBusy("disable");
    try {
      await api("/pmai/sync/disable", { method: "POST", body: "{}" });
      message.success("同步已停用（本地数据与待推送队列保留）");
      await load();
    } catch (e) {
      message.error(errMsg(e));
    }
    setBusy("");
  }

  async function handleSyncNow() {
    setBusy("now");
    try {
      const d = await api("/pmai/sync/now", { method: "POST", body: "{}" });
      const s = d?.stats || {};
      message.success(
        `同步完成：推送 ${s.pushed || 0}（接受 ${s.accepted || 0}，冲突 ${s.conflicts || 0}），拉取 ${s.pulled || 0}（应用 ${s.applied || 0}，shadow ${s.shadowed || 0}）`
      );
      await load();
    } catch (e) {
      message.error(errMsg(e));
    }
    setBusy("");
  }

  async function handleResolve(id, mode, fields) {
    setBusy("resolve-" + id);
    try {
      await api("/pmai/sync/resolve", {
        method: "POST",
        body: JSON.stringify({ id, mode, fields }),
      });
      message.success("冲突已解决");
      setSelectModal(null);
      await load();
    } catch (e) {
      message.error(errMsg(e));
    }
    setBusy("");
  }

  async function handleRebaseline() {
    setBusy("rebaseline");
    try {
      const d = await api("/pmai/sync/rebaseline", {
        method: "POST",
        body: JSON.stringify({ confirm: true }),
      });
      setRebaselineResult(d);
      message.success(`rebaseline 完成：baseline_seq=${d.baseline_seq}, epoch=${d.baseline_epoch}`);
      await load();
    } catch (e) {
      message.error(errMsg(e));
    }
    setBusy("");
  }

  async function handleUpdateToken() {
    const t = newToken.trim();
    if (!t) {
      message.warning("请输入新的同步 Token");
      return;
    }
    setBusy("token");
    try {
      const d = await api("/pmai/sync/token", {
        method: "POST",
        body: JSON.stringify({ token: t, master_password: newTokenPass }),
      });
      message.success(
        d.storage === "credential"
          ? "Token 已加密保存到凭据库（aipmc-sync）"
          : "服务端使用 AIPMC_SYNC_TOKEN 环境变量（未落盘；如需改 token 请更新环境变量或填写主密码加密保存）"
      );
      setNewToken("");
      setNewTokenPass("");
      await load();
    } catch (e) {
      message.error(errMsg(e));
    }
    setBusy("");
  }

  function openSelectModal(conflict) {
    const fields = parseFields(conflict.note);
    const choices = {};
    fields.forEach(f => { choices[f] = f === "status" ? "local" : "local"; });
    setSelectModal({ conflict, fields, choices });
  }

  // ── 冲突表格列 ──────────────────────────────────────────────────
  const conflictColumns = [
    {
      title: "表",
      dataIndex: "table",
      key: "table",
      width: 110,
      render: (t) => <Tag>{t}</Tag>,
    },
    {
      title: "record_key",
      dataIndex: "key",
      key: "key",
      width: 180,
      render: (k) => <Text code style={{ fontSize: 11 }}>{shortJSON(k, 60)}</Text>,
    },
    {
      title: "冲突字段 / 说明",
      key: "note",
      width: 170,
      render: (_, c) => {
        const fields = parseFields(c.note);
        if (fields.length) return <Space size={4} wrap>{fields.map(f => <Tag color="orange" key={f}>{f}</Tag>)}</Space>;
        return <Text type="secondary" style={{ fontSize: 12 }}>{shortJSON(c.note, 80) || "—"}</Text>;
      },
    },
    {
      title: "本地 / 远端版本",
      key: "ver",
      width: 130,
      render: (_, c) => (
        <div style={{ fontSize: 12 }}>
          <div>local base: {c.base_version}</div>
          <div>remote ver: {c.remote_version}</div>
        </div>
      ),
    },
    {
      title: "本地值 / 远端值",
      key: "json",
      render: (_, c) => (
        <div style={{ fontSize: 11, wordBreak: "break-all" }}>
          <div><Text type="secondary">local:</Text> {shortJSON(c.local_json, 120)}</div>
          <div><Text type="secondary">remote:</Text> {shortJSON(c.remote_json, 120)}</div>
        </div>
      ),
    },
    {
      title: "操作",
      key: "actions",
      width: 270,
      render: (_, c) => {
        const fields = parseFields(c.note);
        const isErr = String(c.id || "").startsWith("err-");
        return (
          <Space size={4} wrap>
            {isErr ? (
              <Popconfirm title="丢弃该毒丸并删除待推送 op？" onConfirm={() => handleResolve(c.id, "discard_local")}>
                <Button size="small" danger>丢弃毒丸</Button>
              </Popconfirm>
            ) : (
              <>
                <Button size="small" onClick={() => handleResolve(c.id, "keep_local")}>保留本地</Button>
                <Button size="small" onClick={() => handleResolve(c.id, "accept_remote")}>接受远端</Button>
                {fields.length > 0 && (
                  <Button size="small" type="primary" onClick={() => openSelectModal(c)}>逐字段选择</Button>
                )}
              </>
            )}
          </Space>
        );
      },
    },
  ];

  const enablePreviewEntries = enablePreview ? Object.entries(enablePreview.preview?.counts || {}) : [];
  const bindConfirmData = bindConfirm?.confirm;

  return (
    <div style={{ maxWidth: 1280 }}>
      <Space style={{ marginBottom: 12 }} wrap>
        <Title level={4} style={{ margin: 0 }}><SyncOutlined /> 远程数据库同步</Title>
        <Button icon={<ReloadOutlined />} onClick={load} loading={loading}>刷新状态</Button>
        {enabled && (
          <Button icon={<ThunderboltOutlined />} onClick={handleSyncNow} loading={busy === "now"}>
            立即同步一次
          </Button>
        )}
        {enabled && (
          <Popconfirm
            title="停用远程同步？"
            description="本地数据与待推送队列会保留，只是不再自动同步。"
            onConfirm={handleDisable}
          >
            <Button danger loading={busy === "disable"}>停用同步</Button>
          </Popconfirm>
        )}
        {enabled && (
          <Popconfirm
            title="执行 rebaseline（压缩 changes 日志）？"
            description="服务端 changes 会清空、epoch+1；所有设备（含已追平的）都需要重新绑定。"
            onConfirm={handleRebaseline}
          >
            <Button loading={busy === "rebaseline"}>重基（压缩 changes）</Button>
          </Popconfirm>
        )}
      </Space>

      {loadError && <Alert type="error" showIcon message={`状态加载失败: ${loadError}`} style={{ marginBottom: 12 }} />}

      {status?.rebind_required && (
        <Alert
          type="warning"
          showIcon
          style={{ marginBottom: 12 }}
          message="服务端基线已换代，本设备需要重新绑定"
          description={`${status.rebind_reason || ""} — 重新绑定会保留本地非同步表、local-only 行与未推送 outbox（需要先停掉其他终端里的 aipmc agent / MCP 进程）。`}
        />
      )}
      {status?.remote_error && (
        <Alert
          type="warning"
          showIcon
          style={{ marginBottom: 12 }}
          message={`远端不可达: ${status.remote_error}`}
          description="检查服务端地址 / token / 网络，以及服务端是否已启动。"
        />
      )}
      {enabled && status?.remote_check === "not_checked" && (
        <Alert
          type="info"
          showIcon
          style={{ marginBottom: 12 }}
          message="远端状态未查询（不能据此判断是否已追平）"
          description={
            status.remote_check_reason === "credential_locked"
              ? "凭据库已锁定：请在 Settings 解锁凭据库，或设置 AIPMC_SYNC_TOKEN 后刷新。"
              : status.remote_check_reason === "legacy_plaintext_ignored"
                ? "检测到 .pmai/sync.json 中的旧明文 token（已忽略，不再用于认证）：请运行 aipmc sync token set 加密保存后刷新。"
                : "尚未配置同步 token：请运行 aipmc sync token set（或设置 AIPMC_SYNC_TOKEN）后刷新。"
          }
        />
      )}

      {/* ── 状态总览 ─────────────────────────────────────────── */}
      <Card size="small" title="当前状态" style={{ marginBottom: 16 }}>
        <Row gutter={[16, 12]} style={{ marginBottom: 12 }}>
          <Col xs={12} md={4}>
            <Statistic title="同步状态" value={enabled ? "已启用" : "未启用"} valueStyle={{ color: enabled ? "#52c41a" : "#8c8c8c", fontSize: 18 }} />
          </Col>
          <Col xs={12} md={4}>
            <Statistic title="待推送 outbox" value={local.outbox || 0} valueStyle={{ color: local.outbox ? "#faad14" : undefined }} />
          </Col>
          <Col xs={12} md={4}>
            <Statistic title="待解决冲突" value={local.conflicts || 0} valueStyle={{ color: local.conflicts ? "#ff4d4f" : undefined }} />
          </Col>
          <Col xs={12} md={4}>
            <Statistic title="本地游标" value={local.cursor || 0} />
          </Col>
          <Col xs={12} md={4}>
            <Statistic title="远端 head_seq" value={remote?.head_seq ?? "—"} />
          </Col>
          <Col xs={12} md={4}>
            <Statistic title="远端 changes" value={remote?.changes_count ?? "—"} suffix={remote?.changes_warn ? <Tag color="orange">超阈值</Tag> : null} />
          </Col>
        </Row>
        <Descriptions size="small" bordered column={2}>
          <Descriptions.Item label="服务端">{cfg.server_url || "—"}</Descriptions.Item>
          <Descriptions.Item label="项目 ID">
            {cfg.project_id ? <Text code copyable>{cfg.project_id}</Text> : "—"}
          </Descriptions.Item>
          <Descriptions.Item label="设备 ID">{cfg.device_id || "—"}</Descriptions.Item>
          <Descriptions.Item label="Token">{cfg.token_set ? <Tag color="green">已配置</Tag> : <Tag>未配置</Tag>}</Descriptions.Item>
          <Descriptions.Item label="基线 seq / epoch">
            {cfg.baseline_seq ?? 0} / {cfg.baseline_epoch ?? 0}
          </Descriptions.Item>
          <Descriptions.Item label="远端 baseline seq / epoch">
            {remote ? `${remote.baseline_seq} / ${remote.baseline_epoch}` : "—"}
          </Descriptions.Item>
          <Descriptions.Item label="changes 日志大小">
            {remote ? `${fmtBytes(remote.changes_bytes)}（告警阈值 ${remote.changes_warn_rows || 0} 行）` : "—"}
          </Descriptions.Item>
          <Descriptions.Item label="shadow / 本地状态">
            shadow {local.shadow || 0}，本地捕获 {local.enabled ? "开启" : "关闭"}
          </Descriptions.Item>
          <Descriptions.Item label="数据库路径" span={2}>{status?.db_path || "—"}</Descriptions.Item>
        </Descriptions>
      </Card>

      {/* ── 操作区 ─────────────────────────────────────────── */}
      <Row gutter={16} style={{ marginBottom: 16 }}>
        <Col xs={24} lg={12}>
          <Card
            size="small"
            title={<span><CloudUploadOutlined /> ① 主设备：启用远程同步</span>}
            extra={<Tag color="blue">仅第一台设备</Tag>}
          >
            <Paragraph type="secondary" style={{ fontSize: 12 }}>
              把本机当前数据库作为唯一基线上传到服务端；需要服务端已启动并拿到 token。
              首次启用后会生成快照并上传（数据大时需要一点时间）。
            </Paragraph>
            <Form form={enableForm} layout="vertical" size="small">
              <Form.Item name="server_url" label="服务端地址" rules={[{ required: true, message: "填写服务端地址，如 https://sync.example.com" }]}>
                <Input placeholder="https://sync.example.com 或 http://127.0.0.1:8787" />
              </Form.Item>
              <Form.Item name="token" label="同步 Token">
                <Input.Password placeholder="与服务端 --token 一致（不会明文落盘）" />
              </Form.Item>
              <Form.Item name="master_password" label="凭据库主密码（用于加密保存 token）">
                <Input.Password placeholder="凭据库已解锁可留空；否则必填（首次会自动创建 profile）" />
              </Form.Item>
              <Form.Item name="name" label="项目名称（可选）">
                <Input placeholder="默认当前目录名" />
              </Form.Item>
              <Form.Item name="project_id" label="项目 ID（可选，留空自动生成）">
                <Input placeholder="prj_xxx" />
              </Form.Item>
              <Button type="primary" icon={<CloudUploadOutlined />} onClick={handleEnablePreview} loading={busy === "enable"} disabled={enabled}>
                {enabled ? "已启用" : "预览并启用"}
              </Button>
            </Form>
          </Card>
        </Col>
        <Col xs={24} lg={12}>
          <Card
            size="small"
            title={<span><LinkOutlined /> ② 其他设备：绑定到主设备基线</span>}
            extra={<Tag>第二台起</Tag>}
          >
            <Paragraph type="secondary" style={{ fontSize: 12 }}>
              输入主设备 `aipmc sync status` 里的项目 ID。若本机已有数据，会先让你确认并归档为
              <Text code>pmai.db.discarded-&lt;ts&gt;</Text>，再装入远端基线。
              <b>绑定前请先关闭其他终端里的 aipmc agent / MCP 进程</b>。
            </Paragraph>
            <Form form={bindForm} layout="vertical" size="small">
              <Form.Item name="server_url" label="服务端地址" rules={[{ required: true, message: "填写服务端地址" }]}>
                <Input placeholder="https://sync.example.com" />
              </Form.Item>
              <Form.Item name="project_id" label="项目 ID" rules={[{ required: true, message: "填写主设备项目 ID（prj_...）" }]}>
                <Input placeholder="prj_xxx" />
              </Form.Item>
              <Form.Item name="token" label="同步 Token">
                <Input.Password placeholder="与服务端 --token 一致（不会明文落盘）" />
              </Form.Item>
              <Form.Item name="master_password" label="凭据库主密码（用于加密保存 token）">
                <Input.Password placeholder="凭据库已解锁可留空；否则必填（首次会自动创建 profile）" />
              </Form.Item>
              <Form.Item name="device_id" label="设备 ID（可选）">
                <Input placeholder="默认 ~/.aipmc/device_id" />
              </Form.Item>
              <Button type="primary" icon={<LinkOutlined />} onClick={() => handleBindRequest(false)} loading={busy === "bind"}>
                {status?.rebind_required ? "重新绑定（保留本地数据）" : "绑定"}
              </Button>
            </Form>
          </Card>
        </Col>
      </Row>

      {/* ── 冲突列表 ─────────────────────────────────────────── */}
      {conflicts.length > 0 && (
        <Card
          size="small"
          title={<span><WarningOutlined /> 待解决冲突（{conflicts.length}）</span>}
          style={{ marginBottom: 16 }}
        >
          <Table
            dataSource={conflicts}
            columns={conflictColumns}
            rowKey="id"
            size="small"
            pagination={false}
            scroll={{ x: 1000 }}
          />
        </Card>
      )}

      {/* ── 更新 Token（轮换） ──────────────────────────────── */}
      {enabled && (
        <Card size="small" title="更新同步 Token（轮换）" style={{ marginBottom: 16 }}>
          <Space wrap>
            <Input.Password
              placeholder="粘贴新的同步 Token"
              value={newToken}
              onChange={(e) => setNewToken(e.target.value)}
              style={{ width: 360 }}
            />
            <Input.Password
              placeholder="凭据库主密码（已解锁可留空）"
              value={newTokenPass}
              onChange={(e) => setNewTokenPass(e.target.value)}
              style={{ width: 220 }}
            />
            <Button type="primary" onClick={handleUpdateToken} loading={busy === "token"}>
              保存新 Token
            </Button>
          </Space>
          <div style={{ color: "#888", fontSize: 12, marginTop: 8 }}>
            轮换顺序：先在服务端加入新 token（多个 --token / --tokens-file 热更新，旧 token 仍可用）→ 在所有设备更新为新 token → 再从服务端移除旧 token。
            Token 只允许加密保存到凭据库（aipmc-sync），不会写入 sync.json 明文：凭据库已解锁时直接保存，否则需填写主密码；保存后后台 worker 立即切换，无需重启。
            也可以用命令行加密保存：<Text code>aipmc sync token set</Text>。
          </div>
        </Card>
      )}

      {/* ── 流程与说明 ──────────────────────────────────────── */}
      <Card size="small" title="使用流程与说明" style={{ marginBottom: 16 }}>
        <Steps
          size="small"
          direction="vertical"
          current={enabled ? 3 : 0}
          items={[
            { title: "准备服务端", description: "在服务器上运行 aipmc-server serve（见下方命令），拿到服务端地址与 token。" },
            { title: "主设备启用", description: "在数据最全的一台机器上，用“① 主设备：启用远程同步”上传基线；记住生成的项目 ID。" },
            { title: "其他设备绑定", description: "其他设备用“② 其他设备：绑定”输入项目 ID 加入；本地已有数据会先确认再归档。" },
            { title: "日常自动同步", description: "保持 aipmc serve 运行，后台 worker 每 10 秒自动 push/pull；也可点“立即同步一次”。" },
            { title: "冲突与重基", description: "冲突在本页解决；服务端 changes 超阈值时点“重基”（会强制所有设备重新绑定）。" },
          ]}
        />
        <Alert
          type="info"
          showIcon
          style={{ margin: "8px 0 12px" }}
          message="重要操作须知"
          description={
            <ul style={{ margin: 0, paddingLeft: 18 }}>
              <li>绑定 / 重新绑定 / 停用前，先关闭其他终端的 <Text code>aipmc agent</Text> / MCP 进程（本页会自动停掉本进程内的同步 worker）。</li>
              <li>“硬删除本地数据”不可恢复；默认归档为 <Text code>pmai.db.discarded-&lt;ts&gt;</Text>。</li>
              <li>所有设备的 aipmc 与服务端 schema 必须一致（当前 v13）；升级请两端一起升级。</li>
              <li>服务端非回环地址必须启用 TLS（<Text code>--tls-cert</Text>/<Text code>--tls-key</Text> 或反向代理）。</li>
            </ul>
          }
        />
        <Collapse
          size="small"
          items={[
            {
              key: "server",
              label: "服务端部署与运行命令",
              children: (
                <div>
                  {codeBlock(`# 编译（Linux x86_64 服务器）
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o aipmc-server .

# 启动（自带 TLS；非 loopback 必须 TLS 或 --insecure-http）
export AIPMC_SERVER_TOKEN='<强随机 token>'
./aipmc-server serve \\
  --data-dir /var/lib/aipmc-server/data \\
  --addr 0.0.0.0:8787 \\
  --tls-cert /etc/aipmc/tls/fullchain.pem \\
  --tls-key  /etc/aipmc/tls/privkey.pem \\
  --changes-warn-rows 50000

# 或由 nginx/caddy 反代 https://sync.example.com → 127.0.0.1:8787，服务端监听回环
./aipmc-server serve --data-dir /var/lib/aipmc-server/data --addr 127.0.0.1:8787 --token "$AIPMC_SERVER_TOKEN"

# 健康检查
curl -fsS https://sync.example.com/healthz   # {"ok":true}`)}
                </div>
              ),
            },
            {
              key: "cli",
              label: "等价的 CLI 命令（备查）",
              children: (
                <div>
                  {codeBlock(`# 状态 / 冲突
aipmc sync status
aipmc sync conflicts

# 主设备启用（先预览，再 --yes）
aipmc sync enable --server https://sync.example.com --yes

# 其他设备绑定（先停 aipmc 进程）
aipmc sync bind --server https://sync.example.com --project-id prj_xxx --yes

# 解决冲突
aipmc sync resolve <id> --keep-local
aipmc sync resolve <id> --accept-remote
aipmc sync resolve <id> --select title=local,status=remote
aipmc sync resolve <id> --discard-local

# 停用 / 立即同步（一个周期）
aipmc sync disable

# 服务端 changes 压缩（rebaseline，之后每台设备都需重新 bind）
aipmc-server sync rebaseline --server https://sync.example.com --token "$AIPMC_SYNC_TOKEN" --project-id prj_xxx --yes

# 后台 worker 随 aipmc serve 启动
aipmc serve`)}
                </div>
              ),
            },
            {
              key: "how",
              label: "同步了什么 / 冲突怎么处理",
              children: (
                <div style={{ fontSize: 13, lineHeight: 1.8 }}>
                  <div>• 同步表：<Text code>discussion_log</Text>、<Text code>links</Text>、<Text code>tasks</Text>、<Text code>task_notes</Text>、<Text code>commits</Text>、<Text code>commit_tasks</Text>。</div>
                  <div>• 不同步：本机非同步表（decisions / bugs / plans / ideas …）以本机为准；短/空 hash commit 只留本地。</div>
                  <div>• 自动合并：tasks / commits 按字段三方合并（review/test 状态严格者胜）；双端改同一字段不同值 → 落冲突。</div>
                  <div>• 冲突解决：<b>保留本地</b> = 重定基后下次推送覆盖远端；<b>接受远端</b> = 丢弃本地待推变更并应用远端；<b>逐字段选择</b> = 每个冲突字段选 local/remote；<b>丢弃毒丸</b> = 仅用于 err- 报错项。</div>
                  <div>• done-gate：任务标 done 需要至少一条通过验证（完整 40/64 位 hash）的 commit；跨端合并出 done 时也会重跑检查。</div>
                </div>
              ),
            },
          ]}
        />
      </Card>

      {/* ── 主设备启用确认 ─────────────────────────────────── */}
      <Modal
        open={!!enablePreview}
        title="确认启用远程同步（本机将成为唯一基线）"
        onCancel={() => setEnablePreview(null)}
        onOk={handleEnableConfirm}
        okText="确认启用并上传基线"
        confirmLoading={busy === "enable-confirm"}
      >
        <Paragraph type="secondary">
          将把本机以下行数上传为服务端基线（快照 VACUUM INTO）。之后其他设备绑定到这里。
        </Paragraph>
        {enablePreview && (
          <Descriptions size="small" bordered column={2}>
            {enablePreviewEntries.map(([k, v]) => (
              <Descriptions.Item key={k} label={k}>{v}</Descriptions.Item>
            ))}
            <Descriptions.Item label="全部业务行" span={2}>{enablePreview.preview?.total}</Descriptions.Item>
          </Descriptions>
        )}
      </Modal>

      {/* ── 其他设备绑定确认 ───────────────────────────────── */}
      <Modal
        open={!!bindConfirm}
        title="本机已有数据，确认绑定？"
        onCancel={() => setBindConfirm(null)}
        footer={[
          <Button key="cancel" onClick={() => setBindConfirm(null)}>取消</Button>,
          <Popconfirm
            key="discard"
            title="确定硬删除本地数据库？此操作不可恢复！"
            onConfirm={() => handleBindConfirm(true)}
          >
            <Button danger loading={busy === "bind-confirm"}>硬删除本地库并绑定</Button>
          </Popconfirm>,
          <Button key="archive" type="primary" loading={busy === "bind-confirm"} onClick={() => handleBindConfirm(false)}>
            归档本地库并绑定
          </Button>,
        ]}
      >
        <Alert
          type="warning"
          showIcon
          style={{ marginBottom: 12 }}
          message={bindConfirmData?.rebind
            ? "这是重新绑定（rebind）：本地非同步表、local-only 行与未推 outbox 会保留/重放。"
            : "首次绑定：本地现有数据库会先被归档，再装入远端基线。"}
        />
        {bindConfirmData && (
          <Descriptions size="small" bordered column={2}>
            <Descriptions.Item label="本地总行数">{bindConfirmData.local_total}</Descriptions.Item>
            <Descriptions.Item label="基线总行数">{bindConfirmData.baseline_total}</Descriptions.Item>
            {Object.entries(bindConfirmData.local_counts || {}).map(([k, v]) => (
              <Descriptions.Item key={"l-" + k} label={`本地 ${k}`}>{v}</Descriptions.Item>
            ))}
            {Object.entries(bindConfirmData.baseline_counts || {}).map(([k, v]) => (
              <Descriptions.Item key={"b-" + k} label={`基线 ${k}`}>{v}</Descriptions.Item>
            ))}
          </Descriptions>
        )}
      </Modal>

      {/* ── 逐字段选择冲突 ─────────────────────────────────── */}
      <Modal
        open={!!selectModal}
        title="逐字段选择冲突解决"
        onCancel={() => setSelectModal(null)}
        onOk={() => {
          if (!selectModal) return;
          handleResolve(selectModal.conflict.id, "select", selectModal.choices);
        }}
        okText="应用选择"
        confirmLoading={busy?.startsWith("resolve-")}
      >
        {selectModal && (
          <div>
            <Paragraph type="secondary">
              为每个冲突字段选择保留本地值还是采用远端值（<Text code>{shortJSON(selectModal.conflict.key, 60)}</Text>）：
            </Paragraph>
            {selectModal.fields.map(f => (
              <div key={f} style={{ display: "flex", alignItems: "center", gap: 12, marginBottom: 8 }}>
                <Text strong style={{ width: 120 }}>{f}</Text>
                <Select
                  style={{ width: 220 }}
                  value={selectModal.choices[f]}
                  onChange={(v) => setSelectModal({
                    ...selectModal,
                    choices: { ...selectModal.choices, [f]: v },
                  })}
                  options={[
                    { value: "local", label: `local: ${shortJSON(selectModal.conflict.local_json, 60)}` },
                    { value: "remote", label: `remote: ${shortJSON(selectModal.conflict.remote_json, 60)}` },
                  ]}
                />
              </div>
            ))}
          </div>
        )}
      </Modal>

      {/* ── rebaseline 结果 ────────────────────────────────── */}
      <Modal
        open={!!rebaselineResult}
        title="rebaseline 已完成"
        onCancel={() => setRebaselineResult(null)}
        footer={<Button type="primary" onClick={() => setRebaselineResult(null)}>知道了</Button>}
      >
        {rebaselineResult && (
          <>
            <Alert
              type="warning"
              showIcon
              style={{ marginBottom: 12 }}
              message="所有设备都需要重新绑定"
              description="请到每台设备先关闭 aipmc agent / MCP 进程，再点“重新绑定（保留本地数据）”或在终端执行 aipmc sync bind --yes。"
            />
            <Descriptions size="small" bordered column={2}>
              <Descriptions.Item label="baseline_seq">{rebaselineResult.baseline_seq}</Descriptions.Item>
              <Descriptions.Item label="baseline_epoch">{rebaselineResult.baseline_epoch}</Descriptions.Item>
              <Descriptions.Item label="清空 changes">{rebaselineResult.changes_cleared}</Descriptions.Item>
              <Descriptions.Item label="size">{fmtBytes(rebaselineResult.size_bytes)}</Descriptions.Item>
            </Descriptions>
          </>
        )}
      </Modal>
    </div>
  );
}
