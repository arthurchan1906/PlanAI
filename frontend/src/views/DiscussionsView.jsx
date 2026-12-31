import { useState, useEffect, useRef } from "react";
import { Button, Card, Checkbox, Input, Select, Space, Table, Tag, Typography } from "antd";
import { SearchOutlined, FullscreenOutlined, FullscreenExitOutlined, CopyOutlined } from "@ant-design/icons";
import ReactMarkdown from "react-markdown";
import remarkGfm from "remark-gfm";
import rehypeRaw from "rehype-raw";
import { api } from "../utils/api";

const { Title, Text } = Typography;

// buildUnifiedDiffText — converts hunks to a unified diff text for copying
function buildUnifiedDiffText(filePath, hunks) {
  let text = `--- a/${filePath}\n+++ b/${filePath}\n`;
  for (const h of hunks) {
    text += `@@ -${h.oldStart},${h.oldLines} +${h.newStart},${h.newLines} @@\n`;
    for (const line of h.lines) {
      text += line + "\n";
    }
  }
  return text;
}

// DiffPanel — wraps diff body with file header, copy button, and fullscreen toggle
function DiffPanel({ filePath, hunks, children }) {
  const [full, setFull] = useState(false);
  const hunkCount = hunks ? hunks.length : 0;

  function handleCopy() {
    const text = buildUnifiedDiffText(filePath, hunks || []);
    navigator.clipboard.writeText(text).then(() => {}).catch(() => {});
  }

  const headerButtons = (
    <Space size={4}>
      <Button size="small" type="text" icon={<CopyOutlined />} onClick={handleCopy} />
      <Button size="small" type="text" icon={<FullscreenOutlined />} onClick={() => setFull(true)} />
    </Space>
  );

  if (!full) {
    return (
      <div style={{ border: "1px solid #e8e8e8", borderRadius: 6, overflow: "hidden" }}>
        <div style={{ display: "flex", alignItems: "center", justifyContent: "space-between", padding: "4px 8px", borderBottom: "1px solid #e8e8e8", background: "#fafafa" }}>
          <span>
            <span style={{ fontSize: 12, fontFamily: "monospace", color: "#2f6fec", fontWeight: 500 }}>📄 {filePath}</span>
            {hunkCount > 1 && <Tag style={{ marginLeft: 8, fontSize: 10 }}>{hunkCount} chunks</Tag>}
          </span>
          {headerButtons}
        </div>
        {children}
      </div>
    );
  }
  return (
    <div style={{ position: "fixed", inset: 0, zIndex: 9999, background: "#fff", display: "flex", flexDirection: "column" }}>
      <div style={{ display: "flex", alignItems: "center", justifyContent: "space-between", padding: "6px 16px", borderBottom: "2px solid #e8e8e8", background: "#fafafa", flexShrink: 0 }}>
        <span>
          <span style={{ fontSize: 13, fontFamily: "monospace", color: "#2f6fec", fontWeight: 500 }}>📄 {filePath}</span>
          {hunkCount > 1 && <Tag style={{ marginLeft: 8, fontSize: 10 }}>{hunkCount} chunks</Tag>}
        </span>
        <Space size={8}>
          <Button size="small" type="text" icon={<CopyOutlined />} onClick={handleCopy}>复制</Button>
          <Button size="small" type="primary" icon={<FullscreenExitOutlined />} onClick={() => setFull(false)}>退出全屏</Button>
        </Space>
      </div>
      <div style={{ flex: 1, minHeight: 0, overflow: "auto" }}>{children}</div>
    </div>
  );
}

function processData(data) {
  if (!data.length) return data;
  const result = data.map(d => ({ ...d }));
  for (const r of result) {
    if (r.metadata) {
      try { r._meta = JSON.parse(r.metadata); } catch (e) { r._meta = null; }
    }
  }
  const dates = result.map(r => (r.created_at || "").slice(0, 10));
  for (let i = 0; i < result.length; i++) {
    result[i]._key = result[i].id;
    if (i > 0 && dates[i] === dates[i - 1]) {
      result[i]._dateRowSpan = 0;
    } else {
      let count = 1;
      for (let j = i + 1; j < result.length && dates[j] === dates[i]; j++) count++;
      result[i]._dateRowSpan = count;
    }
  }
  return result;
}

// Single-column unified diff from structuredPatch hunks
function renderUnifiedHunks(hunks) {
  // Fixed width for both line number columns — enough for 4-digit numbers
  const numW = 40;
  const numStyle = {
    display: "inline-block", width: numW, minWidth: numW,
    textAlign: "right", paddingRight: 6,
    color: "#aaa", fontSize: 10, userSelect: "none",
    lineHeight: "20px", minHeight: 20, verticalAlign: "top",
  };
  const codeStyle = (type) => ({
    padding: "0 6px", fontSize: 11,
    fontFamily: "Consolas, 'Courier New', monospace",
    whiteSpace: "pre", lineHeight: "20px", minHeight: 20,
    background: type === "removed" ? "#fff1f0"
      : type === "added" ? "#f6ffed"
      : "transparent",
    color: type === "removed" ? "#cf1322"
      : type === "added" ? "#389e0d"
      : "#555",
  });
  const wrapperStyle = { overflowX: "auto" };

  return hunks.map((h, hi) => {
    let oldNum = h.oldStart;
    let newNum = h.newStart;
    const rows = [];
    for (const raw of h.lines) {
      const m = raw[0];
      if (m === "-") {
        rows.push({ old: oldNum++, _new: null, text: raw.slice(1), type: "removed" });
      } else if (m === "+") {
        rows.push({ old: null, _new: newNum++, text: raw.slice(1), type: "added" });
      } else {
        rows.push({ old: oldNum++, _new: newNum++, text: raw, type: "context" });
      }
    }

    return (
      <div key={hi} style={{ marginBottom: hi < hunks.length - 1 ? 8 : 0 }}>
        <div style={{ fontSize: 10, color: "#888", padding: "2px 8px", background: "#f0f5ff", fontFamily: "monospace" }}>
          @@ -{h.oldStart},{h.oldLines} +{h.newStart},{h.newLines} @@
        </div>
        <div style={wrapperStyle}>
          {rows.map((r, ri) => (
            <div key={ri} style={{ display: "flex", borderBottom: "1px solid #f5f5f5", minHeight: 20, background: r.type === "removed" ? "#fff1f0" : r.type === "added" ? "#f6ffed" : "transparent" }}>
              <span style={numStyle}>{r.old != null ? r.old : ""}</span>
              <span style={numStyle}>{r._new != null ? r._new : ""}</span>
              <span style={codeStyle(r.type)}>{r.text}</span>
            </div>
          ))}
        </div>
      </div>
    );
  });
}

// LCS-based fallback for old records that have old_string/new_string but no hunks
function renderLCSFallback(oldStr, newStr) {
  const oldLines = oldStr.split("\n");
  const newLines = newStr.split("\n");
  const m = oldLines.length, n = newLines.length;
  const dp = Array.from({ length: m + 1 }, () => new Int32Array(n + 1));
  for (let i = 1; i <= m; i++)
    for (let j = 1; j <= n; j++)
      dp[i][j] = oldLines[i - 1] === newLines[j - 1]
        ? dp[i - 1][j - 1] + 1
        : Math.max(dp[i - 1][j], dp[i][j - 1]);

  const rows = [];
  let i = m, j = n;
  while (i > 0 || j > 0) {
    if (i > 0 && j > 0 && oldLines[i - 1] === newLines[j - 1]) {
      rows.unshift({ old: i, _new: j, text: oldLines[i - 1], type: "context" }); i--; j--;
    } else if (j > 0 && (i === 0 || dp[i][j - 1] >= dp[i - 1][j])) {
      rows.unshift({ old: null, _new: j, text: newLines[j - 1], type: "added" }); j--;
    } else {
      rows.unshift({ old: i, _new: null, text: oldLines[i - 1], type: "removed" }); i--;
    }
  }

  const numW = 40;
  const numStyle = {
    display: "inline-block", width: numW, minWidth: numW,
    textAlign: "right", paddingRight: 6,
    color: "#aaa", fontSize: 10, userSelect: "none",
    lineHeight: "20px", minHeight: 20,
  };
  const codeStyle = (t) => ({
    padding: "0 6px", fontSize: 11,
    fontFamily: "Consolas, 'Courier New', monospace",
    whiteSpace: "pre", lineHeight: "20px", minHeight: 20,
    background: t === "removed" ? "#fff1f0" : t === "added" ? "#f6ffed" : "transparent",
    color: t === "removed" ? "#cf1322" : t === "added" ? "#389e0d" : "#555",
  });
  return (
    <div style={{ maxHeight: 420, overflow: "auto" }}>
      {rows.map((r, ri) => (
        <div key={ri} style={{ display: "flex", borderBottom: "1px solid #f5f5f5", minHeight: 20, background: r.type === "removed" ? "#fff1f0" : r.type === "added" ? "#f6ffed" : "transparent" }}>
          <span style={numStyle}>{r.old != null ? r.old : ""}</span>
          <span style={numStyle}>{r._new != null ? r._new : ""}</span>
          <span style={codeStyle(r.type)}>{r.text}</span>
        </div>
      ))}
    </div>
  );
}

function renderContent(c, role, metadata) {
  const text = (c || "").replace(/\\n/g, "\n").trim();
  const isTool = /^[🔧📝👁🔍📂🌐🛠🆕🤖❓📋📡]/.test(text);
  const isEdit = isTool && /^📝/.test(text);
  const md = !isTool && role === "assistant";

  // New file
  const newFileMeta = (metadata && metadata.type === "new_file" && metadata.file_path)
    ? metadata : null;
  // Edit/Write with hunks (new format)
  const hunksMeta = (metadata && metadata.type === "edit" && metadata.hunks && metadata.hunks.length > 0)
    ? metadata : null;
  // Old format: old_string/new_string without hunks
  const legacyMeta = (!hunksMeta && metadata && metadata.type === "edit"
    && metadata.old_string !== undefined && metadata.new_string !== undefined)
    ? metadata : null;

  if (newFileMeta) {
    return (
      <div style={{ padding: "3px 8px", display: "flex", alignItems: "center", gap: 6 }}>
        <span style={{ fontSize: 15 }}>📄</span>
        <span style={{ fontSize: 12, fontFamily: "monospace", color: "#2f6fec", fontWeight: 500 }}>
          {newFileMeta.file_path}
        </span>
        <Tag color="green" style={{ fontSize: 10, margin: 0 }}>新建</Tag>
      </div>
    );
  }

  if (hunksMeta) {
    return (
      <DiffPanel filePath={hunksMeta.file_path} hunks={hunksMeta.hunks}>
        {renderUnifiedHunks(hunksMeta.hunks)}
      </DiffPanel>
    );
  }

  if (legacyMeta) {
    return (
      <DiffPanel filePath={legacyMeta.file_path}>
        {renderLCSFallback(legacyMeta.old_string, legacyMeta.new_string)}
      </DiffPanel>
    );
  }

  // Fallback: plain text diff (no metadata at all)
  function renderPlainDiff(content) {
    const lines = content.split("\n");
    // Detect file path header: "📝 path/to/file" or "📄 path/to/file"
    let fileHeader = null;
    let diffStart = 0;
    if (lines.length > 0) {
      const m = lines[0].match(/^([📝🆕📄])\s*(.+)$/);
      if (m) {
        fileHeader = { icon: m[1], path: m[2].trim() };
        diffStart = 1;
      }
    }
    const hasHeader = !fileHeader && lines.length > 0 && !lines[0].startsWith("-") && !lines[0].startsWith("+");
    const numW = 40;
    const numStyle = {
      display: "inline-block", width: numW, minWidth: numW,
      textAlign: "right", paddingRight: 6,
      color: "#aaa", fontSize: 10, userSelect: "none",
      lineHeight: "20px", minHeight: 20,
    };
    let lineNum = 1;
    const rows = [];
    // Render file header if detected
    if (fileHeader) {
      rows.push(
        <div key="header" style={{ display: "flex", alignItems: "center", gap: 6, padding: "4px 8px", background: "#fafafa", borderBottom: "1px solid #e8e8e8" }}>
          <span style={{ fontSize: 15 }}>{fileHeader.icon}</span>
          <span style={{ fontSize: 12, fontFamily: "monospace", color: "#2f6fec", fontWeight: 500 }}>{fileHeader.path}</span>
        </div>
      );
    }
    for (let i = diffStart; i < lines.length; i++) {
      const line = lines[i];
      let bg, color;
      if (line.startsWith("-")) { bg = "#fff1f0"; color = "#cf1322"; }
      else if (line.startsWith("+")) { bg = "#f6ffed"; color = "#389e0d"; }
      else { bg = "transparent"; color = "#555"; }
      const isHeader = hasHeader && i === 0;
      rows.push(
        <div key={i} style={{ display: "flex", borderBottom: "1px solid #f5f5f5", minHeight: 20, background: bg }}>
          <span style={numStyle}>{isHeader ? "" : lineNum++}</span>
          <span style={{ padding: "0 6px", fontSize: 11, fontFamily: "Consolas, \'Courier New\', monospace", whiteSpace: "pre", lineHeight: "20px", color }}>
            {line || "\u00a0"}
          </span>
        </div>
      );
    }
    return rows;
  }


  if (isEdit && text.includes("\n")) {
    return <div style={{ padding: "4px 0" }}>{renderPlainDiff(text)}</div>;
  }

  if (isEdit) {
    return (
      <div style={{ whiteSpace: "pre-wrap", wordBreak: "break-word", fontSize: 12, fontFamily: "monospace", color: "#888", padding: "6px 8px" }}>
        {text}
      </div>
    );
  }

  return (
    <div style={{
      whiteSpace: md ? "normal" : "pre-wrap", wordBreak: "break-word",
      fontSize: isTool ? 12 : 14, fontFamily: isTool ? "monospace" : undefined,
      color: isTool ? "#888" : "#333", padding: "6px 8px",
      background: role === "user" ? "#e6f7ff" : "transparent",
      borderRadius: role === "user" ? 4 : 0,
    }}>
      {isTool || role === "user" ? text : (
        <div className="markdown-body" style={{ fontSize: 14 }}>
          <ReactMarkdown remarkPlugins={[remarkGfm]} rehypePlugins={[rehypeRaw]}
            components={{
              table: ({node, ...p}) => <table style={{borderCollapse:"collapse",margin:"0.2em 0",fontSize:13,width:"auto"}} {...p} />,
              th: ({node, ...p}) => <th style={{border:"1px solid #ddd",padding:"4px 8px",textAlign:"left"}} {...p} />,
              td: ({node, ...p}) => <td style={{border:"1px solid #ddd",padding:"3px 8px",textAlign:"left"}} {...p} />,
            }}
          >{text}</ReactMarkdown>
        </div>
      )}
    </div>
  );
}

const mdStyles = `
.markdown-body p { margin: 0.2em 0 !important; }
.markdown-body p:first-child { margin-top: 0 !important; }
.markdown-body p:last-child { margin-bottom: 0 !important; }
.markdown-body table { margin: 0.2em 0 !important; font-size: 13px; width: auto !important; border-collapse: collapse !important; }
.markdown-body thead th { padding: 4px 8px !important; text-align: left !important; border: 1px solid #ddd !important; }
.markdown-body tbody td { padding: 3px 8px !important; text-align: left !important; border: 1px solid #ddd !important; }
.markdown-body h1,.markdown-body h2,.markdown-body h3,.markdown-body h4 { margin: 0.3em 0 !important; }
.markdown-body pre { margin: 0.3em 0 !important; }
.markdown-body blockquote { margin: 0.3em 0 !important; padding: 0.3em 0.8em !important; }
.markdown-body ul,.markdown-body ol { margin: 0.2em 0 !important; padding-left: 1.5em; }
`;

export default function DiscussionsView() {
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState("");
  const [discussions, setDiscussions] = useState([]);
  const [total, setTotal] = useState(0);
  const [page, setPage] = useState(1);
  const [query, setQuery] = useState("");
  const [source, setSource] = useState("");
  const [range, setRange] = useState("30d");
  const [sources, setSources] = useState([]);
  const [showUser, setShowUser] = useState(true);
  const [showAgent, setShowAgent] = useState(true);
  const [showTool, setShowTool] = useState(true);

  function buildTypeParam() {
    const types = [];
    if (showUser) types.push("user");
    if (showAgent) types.push("assistant");
    if (showTool) types.push("tool");
    return types.length === 0 ? "" : types.length === 3 ? "" : types.join(",");
  }

  async function loadSources() {
    const data = await api("/pmai/discussions/sources");
    if (data.sources) setSources(data.sources);
  }

  const loadSeq = useRef(0);

  async function load(p = 1, srcOverride, rangeOverride) {
    const seq = ++loadSeq.current;
    setPage(p);
    setLoading(true);
    setError("");
    try {
      const params = new URLSearchParams();
      params.set("page", p);
      if (query) params.set("q", query);
      const finalSource = srcOverride !== undefined ? srcOverride : source;
      if (finalSource) params.set("source", finalSource);
      const finalRange = rangeOverride !== undefined ? rangeOverride : range;
      if (finalRange === "all") {
        params.set("since", "all");
      } else {
        params.set("days", String(parseInt(finalRange, 10)));
      }
      const tf = buildTypeParam();
      if (tf) params.set("type", tf);
      const data = await api(`/pmai/discussions?${params}`);
      if (seq !== loadSeq.current) return;
      setDiscussions(processData(data.discussions || []));
      setTotal(data.total || 0);
    } catch (e) {
      if (seq !== loadSeq.current) return;
      setDiscussions([]);
      setTotal(0);
      setError(e?.message || String(e));
    } finally {
      if (seq === loadSeq.current) setLoading(false);
    }
  }

  useEffect(() => { load(1); loadSources(); }, [showUser, showAgent, showTool]);

  return (
    <div>
      <style>{mdStyles}</style>
      <Space style={{ marginBottom: 16 }}>
        <Title level={4} style={{ margin: 0 }}>💬 讨论日志</Title>
      </Space>
      <Card size="small" style={{ marginBottom: 16 }}>
        <Space wrap>
          <Input prefix={<SearchOutlined />} placeholder="搜索..." value={query}
            onChange={(e) => setQuery(e.target.value)} onPressEnter={() => load(1)} style={{ width: 280 }} />
          <Select allowClear placeholder="来源" value={source || undefined}
            onChange={(v) => { setSource(v || ""); load(1, v || ""); }} style={{ width: 140 }}
            options={sources.map(s => ({ value: s, label: s }))} />
          <Select value={range}
            onChange={(v) => { setRange(v); load(1, undefined, v); }} style={{ width: 110 }}
            options={[
              { value: "7d", label: "近 7 天" },
              { value: "30d", label: "近 30 天" },
              { value: "90d", label: "近 90 天" },
              { value: "all", label: "全部历史" },
            ]} />
          <Button type="primary" onClick={() => load(1)}>搜索</Button>
          <Text type={error ? "danger" : "secondary"} style={{ fontSize: 12 }}>
            {error
              ? `加载失败：${error}`
              : loading && range === "all"
                ? "正在搜索全部历史，请稍候…"
                : range === "all"
                  ? "全历史（数据量大时较慢）"
                  : `默认仅搜索近 ${parseInt(range, 10)} 天`}
          </Text>
          <Checkbox checked={showUser} onChange={(e) => setShowUser(e.target.checked)}>👤 用户</Checkbox>
          <Checkbox checked={showAgent} onChange={(e) => setShowAgent(e.target.checked)}>🤖 Agent</Checkbox>
          <Checkbox checked={showTool} onChange={(e) => setShowTool(e.target.checked)}>🔧 工具</Checkbox>
        </Space>
      </Card>
      <Table
        dataSource={discussions} columns={[
          { title: "日期", dataIndex: "created_at", key: "date", width: 100,
            render: (t, row) => ({ children: row._dateRowSpan > 0 ? (t || "").slice(0, 10) : "", props: { rowSpan: row._dateRowSpan } }) },
          { title: "时间", dataIndex: "created_at", key: "time", width: 70,
            render: (t) => <span style={{ fontSize: 12, color: "#999" }}>{(t || "").slice(11, 19)}</span> },
          { title: "", dataIndex: "role", key: "role", width: 45,
            render: (r, row) => /^[🔧✏️👁🔍📂🌐🔎🛠]/.test(row.content || "")
              ? <Tag color="default" style={{ fontSize: 11 }}>🔧</Tag>
              : <Tag color={r === "user" ? "blue" : "green"} style={{ fontSize: 11 }}>{r === "user" ? "👤" : "🤖"}</Tag> },
          { title: "内容", dataIndex: "content", key: "content", render: (c, row) => renderContent(c, row.role, row._meta) },
        ]}
        rowKey="_key" loading={loading} size="small"
        pagination={{ current: page, total, pageSize: 20, onChange: (p) => load(p), showTotal: (t) => `共 ${t} 条` }} />
    </div>
  );
}
