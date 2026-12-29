import { useEffect, useState } from "react";
import {
  App as AntdApp,
  Breadcrumb,
  Button,
  ConfigProvider,
  Layout,
  Menu,
  Select,
  Space,
  Typography,
} from "antd";
import useBootstrap from "./hooks/useBootstrap";
import {
  FolderOpenOutlined,
  BookOutlined,
  BugOutlined,
  BulbOutlined,
  DashboardOutlined,
  FileTextOutlined,
  FundProjectionScreenOutlined,
  SettingOutlined,
  BranchesOutlined,
  CompassOutlined,
  SafetyCertificateOutlined,
  CodeOutlined,
  AppstoreOutlined,
  ProjectOutlined,
  TeamOutlined,
  NodeIndexOutlined,
  MessageOutlined,
  RobotOutlined,
  ApiOutlined,
  CloudServerOutlined,
} from "@ant-design/icons";

// 导入工具和常量
import { api, getProjectContext, setProjectContext } from "./utils/api";
import { todayString, buildCanonPayload, buildCommitPayload, buildBugPayload, buildDocPayload, buildDailyPayload } from "./utils/helpers";
import { NAV_GROUPS, NAV_ITEMS } from "./constants";

// 导入视图组件
import RoadmapView from "./views/RoadmapView";
import VisionsView from "./views/VisionsView";
import CodeView from "./views/CodeView";
import GovernanceView from "./views/GovernanceView";
import IdeasView from "./views/IdeasView";
import DocsView from "./views/DocsView";
import CommitsView from "./views/CommitsView";
import BugsView from "./views/BugsView";
import ThreadsView from "./views/ThreadsView";
import DailyViewHuman from "./views/DailyViewHuman";
import AgentsView from "./views/AgentsView";
import AuditView from "./views/AuditView";
import DiscussionsView from "./views/DiscussionsView";
import ActivityView from "./views/ActivityView";
import MetricsView from "./views/MetricsView";
import SettingsView from "./views/SettingsView";
import ChatView from "./views/ChatView";
import SyncView from "./views/SyncView";

const { Header, Sider, Content } = Layout;
const { Title, Text } = Typography;

function ProjectFooter({ projectPath }) {
  const [fallbackPath, setFallbackPath] = useState("");
  useEffect(() => {
    if (projectPath) return;
    fetch("/health").then(r => r.json()).then(d => {
      if (d.path) setFallbackPath(d.path);
    }).catch(() => {});
  }, [projectPath]);
  const path = projectPath || fallbackPath;
  if (!path) return null;
  return (
    <div title={path} style={{ padding: "8px 16px", borderTop: "1px solid #30363d", color: "#8b949e", fontSize: 11, wordBreak: "break-all" }}>
      {path}
    </div>
  );
}

function ProjectSwitcher({ projectsData, projectsError, selectedPath, onChange, onRetry }) {
  const options = (projectsData?.projects || []).map(p => ({
    value: p.path,
    label: p.name || p.path,
    status: p.current ? "主服务" : p.running ? "运行中" : "按需启动",
  }));
  return (
    <div className="project-switcher">
      <label htmlFor="working-directory"><FolderOpenOutlined /> 工作目录</label>
      {projectsError ? (
        <Space>
          <Text type="danger" title={projectsError}>目录加载失败</Text>
          <Button size="small" onClick={onRetry}>重试</Button>
        </Space>
      ) : (
        <Select
          id="working-directory"
          style={{ width: "100%", minWidth: 0 }}
          value={selectedPath || undefined}
          placeholder={projectsData ? "选择工作目录" : "加载中…"}
          loading={!projectsData}
          options={options}
          onChange={onChange}
          showSearch
          filterOption={(input, option) =>
            [option.label, option.value].some(v => v.toLowerCase().includes(input.trim().toLowerCase()))
          }
          virtual={false}
          optionRender={({ data }) => (
            <div>
              <div>{data.label} <Text type="secondary">（{data.status}）</Text></div>
              <div className="directory-option-path">{data.value}</div>
            </div>
          )}
          notFoundContent={options.length ? "没有匹配的工作目录" : "暂无已注册项目"}
        />
      )}
      {selectedPath && <div className="directory-path" title={selectedPath}>{selectedPath}</div>}
    </div>
  );
}

function getViewFromHash() {
  const raw = window.location.hash.replace(/^#/, "");
  if (raw && NAV_ITEMS.some(i => i.key === raw)) return raw;
  return "activity";
}

function ConsoleApp() {
  const { message } = AntdApp.useApp();
  const [view, setViewState] = useState(getViewFromHash);
  const [projectsData, setProjectsData] = useState(null);
  const [projectsError, setProjectsError] = useState("");

  function refreshProjects() {
    setProjectsError("");
    api("/pmai/projects")
      .then((d) => {
        setProjectsData(d);
        const stored = getProjectContext();
        const list = d.projects || [];
        if (stored && !list.some((p) => p.path === stored)) {
          // 已保存的项目上下文已不在注册表中，回退到当前 serve 项目
          setProjectContext("");
          window.location.reload();
        }
      })
      .catch((err) => {
        setProjectsError(err?.message || "加载项目列表失败");
      });
  }

  useEffect(() => {
    refreshProjects();
  }, []);

  const storedProject = getProjectContext();
  const selectedProjectPath = storedProject || projectsData?.current || "";
  const selectedProject = (projectsData?.projects || []).find((p) => p.path === selectedProjectPath);

  function handleProjectChange(path) {
    if (!path || path === selectedProjectPath) return;
    setProjectContext(path === projectsData?.current ? "" : path);
    window.location.reload();
  }

  function setView(key) {
    setViewState(key);
    window.location.hash = key;
  }

  const {
    loading, busy,
    dashboard, aiContext, nextPacket, handoff, inbox,
    canon, visions, roadmaps, plans, principles,
    codeStatus, recentGitCommits,
    tasks, taskNotes, commits, bugs, ideas, docs, docAudit, decisions, daily,
    threads, threadSuggestions, threadStatus,
    agents, auditLogs,
    loadAll, runAction,
  } = useBootstrap(api, message, view);

  // 搜索/过滤状态
  const [commitSearch, setCommitSearch] = useState("");
  const [commitStatusFilter, setCommitStatusFilter] = useState("");
  const [commitAttentionFilter, setCommitAttentionFilter] = useState("");
  const [bugSearch, setBugSearch] = useState("");
  const [bugStatusFilter, setBugStatusFilter] = useState("");
  const [bugSeverityFilter, setBugSeverityFilter] = useState("");
  const [focusedTaskId, setFocusedTaskId] = useState("");
  const [ideaSearch, setIdeaSearch] = useState("");
  const [ideaStatusFilter, setIdeaStatusFilter] = useState("");
  const [focusedIdeaId, setFocusedIdeaId] = useState("");
  const [decisionSearch, setDecisionSearch] = useState("");
  const [decisionStatusFilter, setDecisionStatusFilter] = useState("");

  // 表单状态
  const [commitForm, setCommitForm] = useState({ title: "", summary: "", evidenceSummary: "", reviewNotes: "", branch: "", taskId: "", decisionId: "", status: "draft", testStatus: "not_run", reviewStatus: "pending", files: "" });
  const [bugForm, setBugForm] = useState({ title: "", description: "", severity: "minor", status: "open", commitId: "" });
  const [ideaForm, setIdeaForm] = useState({
    title: "",
    summary: "",
    impact: "",
    current_summary: "",
    main_question: "",
    recommended_next_action: "continue_discussion",
  });
  const [docForm, setDocForm] = useState({ path: "", type: "", status: "draft", layer: "exploration", sourceOfTruth: false });
  const [decisionForm, setDecisionForm] = useState({ title: "", background: "", decision: "" });
  const [dailyForm, setDailyForm] = useState({ noteDate: todayString(), completed: "", problems: "", risks: "", next: "" });
  const [canonForm, setCanonForm] = useState({ decisionId: "", productGoal: "", engineeringFocus: "", architecture: "", addScope: "", addAvoid: "" });
  const [visionForm, setVisionForm] = useState({ id: null, title: "", summary: "", status: "active", horizon: "long_term" });
  const [principleForm, setPrincipleForm] = useState({ id: null, title: "", summary: "", kind: "governance", status: "active" });

  useEffect(() => {
    function onHashChange() { setViewState(getViewFromHash()); }
    window.addEventListener("hashchange", onHashChange);
    return () => window.removeEventListener("hashchange", onHashChange);
  }, []);

  function runDailyAction(method, successMessage) {
    const query = dailyForm.noteDate ? `?date=${encodeURIComponent(dailyForm.noteDate)}` : "";
    return runAction(
      () => api(`/pmai/daily${query}`, { method, body: JSON.stringify(buildDailyPayload(dailyForm)) }),
      successMessage,
    );
  }

  // 模块间交互回调
  function handleConvertIdeaToTask(idea) {
    return runAction(
      () => api(`/pmai/ideas/${idea.id}/convert`, { method: "POST", body: JSON.stringify({ target_type: "task" }) }),
      "Idea converted to task",
    );
  }

  function handleConvertIdeaToDecision(idea) {
    return runAction(
      () => api(`/pmai/ideas/${idea.id}/convert`, { method: "POST", body: JSON.stringify({ target_type: "decision" }) }),
      "Idea converted to decision",
    );
  }

  function handleCommitFiles(files) {
    setCommitForm({ ...commitForm, files: files.join(" | "), title: `提交: ${files[0]}${files.length > 1 ? ` 等 ${files.length} 个文件` : ''}` });
    message.info(`已选择 ${files.length} 个文件`);
    setView("commits");
  }

  function handleOpenBugCommit(bug) {
    setCommitSearch(bug.commit_title || bug.commit_id || "");
    setCommitStatusFilter("");
    setCommitAttentionFilter("");
    setFocusedTaskId("");
    setView("commits");
  }

  function handleOpenTaskCommit(commitId, commitTitle) {
    setCommitSearch(commitTitle || commitId || "");
    setCommitStatusFilter("");
    setCommitAttentionFilter("");
    setFocusedTaskId("");
    setView("commits");
  }

  function handleUpdateTaskFromPlan(taskId, status) {
    return runAction(() => api(`/pmai/tasks/${taskId}`, { method: "PATCH", body: JSON.stringify({ status }) }), "Task status updated");
  }

  function handleSubmitReview(taskId, content) {
    return runAction(
      () => api(`/pmai/tasks/${taskId}/notes`, { method: "POST", body: JSON.stringify({ content, mode: "review" }) }),
      "审核意见已提交"
    );
  }

  function handleDeleteNote(noteId) {
    return runAction(
      () => api(`/pmai/task-notes/${noteId}`, { method: "DELETE" }),
      "审核意见已删除"
    );
  }

  function handleSearchNavigate(item) {
    if (item.type === "task") {
      setView("planning");
    } else if (item.type === "commit") {
      setCommitSearch(item.title || "");
      setCommitStatusFilter("");
      setCommitAttentionFilter("");
      setFocusedTaskId("");
      setView("commits");
    } else if (item.type === "bug") {
      setBugSearch(item.title || "");
      setView("bugs");
    } else if (item.type === "decision") {
      setDecisionSearch(item.title || "");
      setView("decisions");
    } else if (item.type === "idea") {
      setIdeaSearch(item.title || "");
      setView("ideas");
    }
  }

  function handleViewCommit(commit) {
    message.info(`查看提交详情: ${commit.short_hash || commit.commit_hash?.slice(0, 8)}`);
  }

  function handleCreateTaskFromDaily(item) {
    message.info(`日报项: ${item} — 请通过 aipmc 创建任务`);
  }

  function handleOpenVisionDetail(vision) {
    message.info(`查看愿景 "${vision.title}" 的关联项`);
  }

  function handleOpenIdea(ideaId) {
    setFocusedIdeaId(ideaId || "");
    setIdeaSearch(ideaId || "");
    setIdeaStatusFilter("");
    setView("ideas");
  }

  function handleOpenCommitsForTask(task) {
    setFocusedTaskId(task?.id || "");
    setCommitForm((current) => ({
      ...current,
      taskId: task?.id || current.taskId,
      title: task?.title ? `Evidence for ${task.title}` : current.title,
    }));
    setCommitSearch("");
    setCommitStatusFilter("");
    setCommitAttentionFilter("");
    setView("commits");
  }

  function handleCreateThread(suggestion) {
    return runAction(
      () => api("/pmai/threads", {
        method: "POST",
        body: JSON.stringify({
          title: suggestion.suggested_title,
          summary: suggestion.rationale,
          source: "suggestion",
        }),
      }),
      "Thread created",
    );
  }

  function handleAddToThread(threadId, entityType, entityId) {
    return runAction(
      () => api(`/pmai/threads/${threadId}/items`, {
        method: "POST",
        body: JSON.stringify({ entity_type: entityType, entity_id: entityId }),
      }),
      "Added to thread",
    );
  }

  function handleOpenCommitAttention(attention) {
    setFocusedTaskId("");
    setCommitSearch("");
    setCommitStatusFilter("");
    setCommitAttentionFilter(attention || "");
    setView("commits");
  }

  // 渲染视图
  return (
    <Layout className="console-layout">
      <Sider width={180} className="console-sider" breakpoint="lg" collapsedWidth="0">
        <div className="brand-block"><div className="brand-mark">AIPM</div></div>
        <Menu 
          theme="dark" 
          mode="inline" 
          selectedKeys={[view]} 
          items={NAV_GROUPS.map(group => ({
            key: group.key,
            type: 'group',
            label: group.label,
            children: group.children.map(item => ({
              key: item.key,
              label: item.label,
              icon: ({ chat: <MessageOutlined />, dashboard: <DashboardOutlined />, planning: <AppstoreOutlined />, commits: <BranchesOutlined />, bugs: <BugOutlined />, threads: <NodeIndexOutlined />, decisions: <FundProjectionScreenOutlined />, visions: <CompassOutlined />, discussions: <TeamOutlined />, ideas: <BulbOutlined />, docs: <FileTextOutlined />, daily: <ProjectOutlined />, code: <CodeOutlined />, agents: <RobotOutlined />, audit: <SafetyCertificateOutlined />, settings: <SettingOutlined />, proxy: <ApiOutlined />, sync: <CloudServerOutlined /> })[item.key] || null,
            }))
          }))}
          onClick={({ key }) => {
            if (key === "proxy") {
              api("/pmai/proxy-inspect")
                .then(d => { if (d?.url) window.open(d.url, "_blank"); })
                .catch(() => window.open("http://127.0.0.1:19530/__proxy/inspect", "_blank"));
            } else { setView(key); }
          }}
        />
        <ProjectFooter projectPath={selectedProject?.path || selectedProjectPath} />
      </Sider>
      <Layout>
        <Header className="console-header">
          <div>
            <Breadcrumb
              items={[
                
                { title: NAV_ITEMS.find(i => i.key === view)?.label }
              ]}
              style={{ marginBottom: 8 }}
            />
            <Title level={3} className="header-title">{NAV_ITEMS.find(i => i.key === view)?.label}</Title>
          </div>
          <ProjectSwitcher
            projectsData={projectsData}
            projectsError={projectsError}
            selectedPath={selectedProjectPath}
            onChange={handleProjectChange}
            onRetry={refreshProjects}
          />
        </Header>
        <Content className={`console-content${view === "chat" ? " console-content-fill" : ""}`}>
          {view === "planning" && (
            <RoadmapView
              roadmaps={roadmaps}
              plans={plans}
              visions={visions}
              tasks={tasks}
              taskNotes={taskNotes}
              commits={commits}
              docs={docs}
              ideas={ideas}
              busy={busy}
              onCreateRoadmap={(payload) => runAction(() => api("/pmai/roadmaps", { method: "POST", body: JSON.stringify(payload) }), "Roadmap created")}
              onAdvancePlan={(planId) => runAction(() => api(`/pmai/plans/${planId}/advance`, { method: "POST", body: "{}" }), "Plan advanced")}
              onUpdateTask={handleUpdateTaskFromPlan}
              onSubmitReview={handleSubmitReview}
              onDeleteNote={handleDeleteNote}
              onOpenCommit={handleOpenTaskCommit}
            />
          )}
          {view === "threads" && (
            <ThreadsView
              threads={threads}
              threadSuggestions={threadSuggestions}
              threadStatus={threadStatus}
              plans={plans}
              tasks={tasks}
              commits={commits}
              decisions={decisions}
              busy={busy}
              loading={loading}
              onCreateThread={handleCreateThread}
              onAddToThread={handleAddToThread}
            />
          )}
          {view === "visions" && <VisionsView visions={visions} visionForm={visionForm} setVisionForm={setVisionForm} busy={busy} onCreateVision={p => runAction(() => api(p.id ? `/pmai/visions/${p.id}` : "/pmai/visions", { method: p.id ? "PATCH" : "POST", body: JSON.stringify(p) }), "Vision updated")} onUpdateVision={(id, p) => runAction(() => api(`/pmai/visions/${id}`, { method: "PATCH", body: JSON.stringify(p) }), "Vision updated")} onOpenVisionDetail={handleOpenVisionDetail} tasks={tasks} decisions={decisions} />}
          {view === "principles" && <PrinciplesView principles={principles} principleForm={principleForm} setPrincipleForm={setPrincipleForm} busy={busy} onCreatePrinciple={p => runAction(() => api(p.id ? `/pmai/principles/${p.id}` : "/pmai/principles", { method: p.id ? "PATCH" : "POST", body: JSON.stringify(p) }), "Principle updated")} onUpdatePrinciple={(id, p) => runAction(() => api(`/pmai/principles/${id}`, { method: "PATCH", body: JSON.stringify(p) }), "Principle updated")} tasks={tasks} decisions={decisions} />}
          {view === "code" && <CodeView codeStatus={codeStatus} recentCommits={recentGitCommits} loading={loading} onCommitFiles={handleCommitFiles} onViewCommit={handleViewCommit} />}
          {view === "canon" && <CanonView canon={canon} decisions={decisions} canonForm={canonForm} setCanonForm={setCanonForm} busy={busy} onSubmitCanon={() => runAction(() => api("/pmai/canon/update", { method: "POST", body: JSON.stringify(buildCanonPayload(canonForm)) }), "Canon updated")} />}
          {view === "commits" && <CommitsView commits={commits} tasks={tasks} decisions={decisions} commitSearch={commitSearch} commitStatusFilter={commitStatusFilter} commitAttentionFilter={commitAttentionFilter} setCommitSearch={setCommitSearch} setCommitStatusFilter={setCommitStatusFilter} setCommitAttentionFilter={setCommitAttentionFilter} commitForm={commitForm} setCommitForm={setCommitForm} focusedTaskId={focusedTaskId} busy={busy} onCreateCommit={() => runAction(() => api("/pmai/commits", { method: "POST", body: JSON.stringify(buildCommitPayload(commitForm)) }), "Commit registered")} onUpdateCommit={(id, p) => runAction(() => api(`/pmai/commits/${id}`, { method: "PATCH", body: JSON.stringify(p) }), "Commit updated")} />}
          {view === "bugs" && <BugsView bugs={bugs} commits={commits} bugSearch={bugSearch} bugStatusFilter={bugStatusFilter} bugSeverityFilter={bugSeverityFilter} setBugSearch={setBugSearch} setBugStatusFilter={setBugStatusFilter} setBugSeverityFilter={setBugSeverityFilter} bugForm={bugForm} setBugForm={setBugForm} busy={busy} onCreateBug={() => runAction(() => api("/pmai/bugs", { method: "POST", body: JSON.stringify(buildBugPayload(bugForm)) }), "Bug created")} onUpdateBug={(id, p) => runAction(() => api(`/pmai/bugs/${id}`, { method: "PATCH", body: JSON.stringify(p) }), "Bug updated")} onOpenCommit={handleOpenBugCommit} />}
          {view === "ideas" && (
            <IdeasView
              ideas={ideas}
              ideaSearch={ideaSearch}
              ideaStatusFilter={ideaStatusFilter}
              setIdeaSearch={setIdeaSearch}
              setIdeaStatusFilter={setIdeaStatusFilter}
              ideaForm={ideaForm}
              setIdeaForm={setIdeaForm}
              busy={busy}
              onCreateIdea={() => runAction(() => api("/pmai/ideas", { method: "POST", body: JSON.stringify(ideaForm) }), "Idea created")}
              onUpdateIdea={(id, payload) => runAction(() => api(`/pmai/ideas/${id}`, { method: "PATCH", body: JSON.stringify(payload) }), "Idea updated")}
              onCommentIdea={(id, payload) => runAction(() => api(`/pmai/ideas/${id}/comments`, { method: "POST", body: JSON.stringify(payload) }), "Comment added")}
              onConvertToTask={handleConvertIdeaToTask}
              onConvertToDecision={handleConvertIdeaToDecision}
              focusedIdeaId={focusedIdeaId}
            />
          )}
          {view === "docs" && (
            <DocsView
              docs={docs}
              docAudit={docAudit}
              docForm={docForm}
              setDocForm={setDocForm}
              busy={busy}
              onSubmitDoc={() => runAction(() => api("/pmai/docs", { method: "PATCH", body: JSON.stringify(buildDocPayload(docForm)) }), "Doc updated")}
              onSyncDocs={() => runAction(() => api("/pmai/docs/sync", { method: "POST" }), "Directory synced")}
              onRepairDocs={() => runAction(() => api("/pmai/docs/repair", { method: "POST" }), "Doc records repaired")}
              onPruneDocs={() => runAction(() => api("/pmai/docs/prune", { method: "POST" }), "Archive pruned")}
            />
          )}
          {view === "decisions" && <GovernanceView decisions={decisions} decisionForm={decisionForm} setDecisionForm={setDecisionForm} onCreateDecision={() => runAction(() => api("/pmai/decisions", { method: "POST", body: JSON.stringify({ title: decisionForm.title, background: decisionForm.background, decision: decisionForm.decision, status: "proposed" }) }), "Decision created")} busy={busy} loading={loading} principles={principles} principleForm={principleForm} setPrincipleForm={setPrincipleForm} canon={canon} canonForm={canonForm} setCanonForm={setCanonForm} visions={visions} visionForm={visionForm} setVisionForm={setVisionForm} onCreateVision={p => runAction(() => api("/pmai/visions", { method: "POST", body: JSON.stringify(p) }), "Vision created")} onSubmitCanon={() => runAction(() => api("/pmai/canon/update", { method: "POST", body: JSON.stringify(buildCanonPayload(canonForm)) }), "Canon updated")} />}
          {view === "d_old" && <DecisionsView decisions={decisions} decisionSearch={decisionSearch} decisionStatusFilter={decisionStatusFilter} setDecisionSearch={setDecisionSearch} setDecisionStatusFilter={setDecisionStatusFilter} decisionForm={decisionForm} setDecisionForm={setDecisionForm} busy={busy} onOpenIdea={handleOpenIdea} onCreateDecision={() => runAction(() => api("/pmai/decisions", { method: "POST", body: JSON.stringify(decisionForm) }), "Decision created")} onUpdateDecision={(id, s) => runAction(() => api(`/pmai/decisions/${id}`, { method: "PATCH", body: JSON.stringify({ status: s }) }), "Decision updated")} onCopyIntoCanon={id => { setCanonForm({...canonForm, decisionId: id}); setView("canon"); }} />}
          {view === "agents" && <AgentsView agents={agents} loading={loading} loadAll={loadAll} busy={busy} />}
          {view === "audit" && <AuditView auditLogs={auditLogs} loading={loading} loadAll={loadAll} />}
          {view === "activity" && <ActivityView />}
          {view === "metrics" && <MetricsView />}
        {view === "discussions" && <DiscussionsView />}
          {view === "chat" && <ChatView />}
          {view === "settings" && <SettingsView />}
          {view === "sync" && <SyncView />}
          {view === "daily" && <DailyViewHuman daily={daily} dailyForm={dailyForm} setDailyForm={setDailyForm} busy={busy} onAppendDaily={() => runDailyAction("POST", "Daily note updated")} onReplaceDaily={() => runDailyAction("PUT", "Daily note replaced")} tasks={tasks} commits={commits} onCreateTaskFromDaily={handleCreateTaskFromDaily} />}
        </Content>
      </Layout>
    </Layout>
  );
}

export default function App() {
  return (
    <ConfigProvider theme={{
      token: {
        colorPrimary: "#2f6fec",
        borderRadius: 8,
      },
      components: {
        Button: { primaryShadow: "none" },
      },
    }}>
      <AntdApp><ConsoleApp /></AntdApp>
    </ConfigProvider>
  );
}
