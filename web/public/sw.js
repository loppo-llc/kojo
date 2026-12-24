self.addEventListener("push", (event) => {
  let data = {};
  try {
    data = event.data.json();
  } catch {
    // fallback
  }

  let title = "kojo";
  let body = "";
  let tag = "kojo";
  let navData = {};
  let renotify = false;

  const threadId = data.threadId || data.groupId;
  if (data.type === "agent_chat_done" && threadId) {
    // Thread reply: separate tag per thread so it neither replaces nor is
    // replaced by the agent's main-chat notification; clicking opens the
    // thread itself.
    title = data.threadName
      ? `${data.name || "Agent"} · ${data.threadName}`
      : data.name || "Agent";
    body = data.preview || "Response ready";
    tag = `kojo-thread-${threadId}`;
    navData = { agentId: data.agentId, threadId };
  } else if (data.type === "agent_chat_done") {
    title = data.name || "Agent";
    body = data.preview || "Response ready";
    tag = `kojo-agent-${data.agentId}`;
    navData = { agentId: data.agentId };
  } else if (data.type === "agent_awaiting_input") {
    title = `回答待ち: ${data.name || "Agent"}`;
    body = "エージェントが質問への回答を待っています";
    tag = `kojo-agent-${data.agentId}`;
    navData = { agentId: data.agentId };
    renotify = true;
  } else if (data.type === "agent_attention") {
    title = `呼び出し: ${data.name || "Agent"}`;
    body = data.reason || "エージェントがあなたを呼んでいます";
    tag = data.at
      ? `kojo-attention-${data.agentId}-${data.at}`
      : `kojo-attention-${data.agentId}`;
    navData = { agentId: data.agentId };
    renotify = true;
  }

  event.waitUntil(
    self.registration.showNotification(title, {
      body,
      tag,
      data: navData,
      renotify,
    })
  );
});

self.addEventListener("notificationclick", (event) => {
  event.notification.close();
  const { agentId, threadId, groupId } = event.notification.data || {};
  const tid = threadId || groupId;
  const url = tid
    ? `/threads/${encodeURIComponent(tid)}`
    : agentId
      ? `/agents/${agentId}`
      : "/";
  event.waitUntil(
    clients.matchAll({ type: "window" }).then((windowClients) => {
      for (const client of windowClients) {
        if ("focus" in client) {
          client.navigate(url);
          return client.focus();
        }
      }
      return clients.openWindow(url);
    })
  );
});
