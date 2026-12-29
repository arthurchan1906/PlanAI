// API 请求封装

const PROJECT_CONTEXT_KEY = "aipmc.projectContext";

// 使用 sessionStorage：每个标签页独立的项目上下文（多标签页可同时操作不同项目），
// 同一标签页内刷新（切换项目触发 reload）仍保留。
let projectContext = "";
try {
  projectContext = sessionStorage.getItem(PROJECT_CONTEXT_KEY) || "";
  if (!projectContext) {
    const legacy = localStorage.getItem(PROJECT_CONTEXT_KEY) || "";
    if (legacy) {
      projectContext = legacy;
      sessionStorage.setItem(PROJECT_CONTEXT_KEY, legacy);
      localStorage.removeItem(PROJECT_CONTEXT_KEY);
    }
  }
} catch {
  projectContext = "";
}

export function getProjectContext() {
  return projectContext;
}

export function setProjectContext(path) {
  projectContext = path || "";
  try {
    if (projectContext) sessionStorage.setItem(PROJECT_CONTEXT_KEY, projectContext);
    else sessionStorage.removeItem(PROJECT_CONTEXT_KEY);
  } catch {
    // storage unavailable — memory value still works for this tab
  }
}

function projectHeaders() {
  // X-AIPM-CSRF proves the request came from our own UI (cross-origin pages
  // cannot set custom headers without a CORS preflight, which is not allowed).
  const headers = { "X-AIPM-CSRF": "1" };
  if (!projectContext) return headers;
  // HTTP header values must be ByteString; encode non-ASCII paths (e.g. /项目/加密软件).
  headers["X-AIPM-Project"] = "enc:" + encodeURIComponent(projectContext);
  return headers;
}

export async function api(path, options = {}) {
  const { headers, ...rest } = options;
  const response = await fetch(path, {
    ...rest,
    headers: {
      "Content-Type": "application/json",
      ...projectHeaders(),
      ...(headers || {}),
    },
  });
  if (!response.ok) {
    const text = await response.text();
    throw new Error(text || `Request failed: ${response.status}`);
  }
  return response.json();
}

// Chat API helpers
export async function chatSendStream(message, sessionId, handlers = {}) {
  console.log("[chatSendStream] calling /pmai/chat/send/stream");
  const response = await fetch("/pmai/chat/send/stream", {
    method: "POST",
    headers: { "Content-Type": "application/json", ...projectHeaders() },
    body: JSON.stringify({ message, session_id: sessionId }),
  });
  if (!response.ok) {
    const text = await response.text();
    throw new Error(text || `Request failed: ${response.status}`);
  }
  if (!response.body) {
    throw new Error("Streaming not supported");
  }

  const reader = response.body.getReader();
  const decoder = new TextDecoder();
  let buffer = "";

  while (true) {
    const { done, value } = await reader.read();
    if (done) break;
    buffer += decoder.decode(value, { stream: true });
    const blocks = buffer.split("\n\n");
    buffer = blocks.pop() || "";
    for (const block of blocks) {
      if (!block.trim()) continue;
      let event = "message";
      let data = "";
      for (const line of block.split("\n")) {
        if (line.startsWith("event: ")) event = line.slice(7).trim();
        else if (line.startsWith("data: ")) data = line.slice(6);
      }
      if (!data) continue;
      let payload;
      try {
        payload = JSON.parse(data);
      } catch {
        continue;
      }
      switch (event) {
        case "token":
          handlers.onToken?.(payload.content || "");
          break;
        case "tool_start":
          handlers.onToolStart?.(payload);
          break;
        case "tool_result":
          handlers.onToolResult?.(payload);
          break;
        case "done":
          handlers.onDone?.(payload);
          break;
        case "error":
          handlers.onError?.(payload.message || "Agent error");
          break;
        default:
          break;
      }
    }
  }
}

export async function chatSend(message, sessionId) {
  return api("/pmai/chat/send", {
    method: "POST",
    body: JSON.stringify({ message, session_id: sessionId }),
  });
}

export async function chatGetSessions() {
  return api("/pmai/chat/sessions");
}

export async function chatGetSession(id) {
  return api(`/pmai/chat/session?id=${encodeURIComponent(id)}`);
}
