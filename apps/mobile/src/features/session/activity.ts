import { sessionBusy, toMillis, type BackgroundJob, type ModelInfo, type SessionInfo, type SessionMessage } from "@/opencode/client"

export type RunningActivity =
  | {
      kind: "tool"
      key: string
      label: string
      sessionId: string
      status?: string
      started?: number
      /** Short, single-line summary of the tool input (file path, command...). */
      detail?: string
      error?: string
    }
  | {
      kind: "shell"
      key: string
      label: string
      sessionId: string
      status?: string
      started?: number
      detail?: string
      shellId?: string
    }
  | {
      kind: "subagent"
      key: string
      label: string
      sessionId: string
      started?: number
      detail?: string
    }
  | {
      kind: "job"
      key: string
      label: string
      jobId: string
      status: string
      started?: number
      detail?: string
    }

/** A background shell older than this is assumed to have died silently. */
const SHELL_STALE_MS = 10 * 60_000
const TOOL_STALE_MS = 3 * 60_000

/** Flattens a tool input into a one-line detail string for the task sheet. */
function toolDetail(input: unknown): string | undefined {
  if (input === null || input === undefined) return undefined
  if (typeof input === "string") {
    const first = input.split("\n").find((line) => line.trim())
    return first?.slice(0, 160)
  }
  if (typeof input !== "object") return undefined
  const record = input as Record<string, unknown>
  const preferred = ["filePath", "path", "file", "command", "cmd", "url", "pattern", "query", "description"]
  for (const key of preferred) {
    const value = record[key]
    if (typeof value === "string" && value.trim()) {
      return `${key}: ${value.trim().slice(0, 140)}`
    }
  }
  const first = Object.entries(record).find(([, value]) => typeof value === "string" && value.trim())
  if (first) return `${first[0]}: ${(first[1] as string).trim().slice(0, 140)}`
  return undefined
}

/**
 * Lists what should be shown as a background task.
 *
 * A tool block only counts while the agent is actually working: opencode keeps
 * a tool's `state.status` at "running" in the stored message when the final
 * update is lost, which used to leave "1 task running" and a dead stop button
 * on an idle session forever. Background shells may legitimately outlive the
 * turn, so they are kept while reasonably recent.
 */
export function runningActivities(
  messages: SessionMessage[],
  children: SessionInfo[],
  options: { busy?: boolean; now?: number; runningShellIds?: ReadonlySet<string>; jobs?: BackgroundJob[] } = {},
): RunningActivity[] {
  const activities: RunningActivity[] = []
  const now = options.now ?? Date.now()
  const busy = options.busy ?? false
  const jobs = options.jobs ?? []
  const jobShellIds = new Set(jobs.map((job) => job.shellID))
  const jobChildIds = new Set(jobs.map((job) => job.childSessionID))

  for (const message of messages) {
    if (message.type === "shell" && message.status === "running") {
      const shellId = message.shellID
      if (shellId && jobShellIds.has(shellId)) continue
      if (options.runningShellIds && shellId) {
        if (!options.runningShellIds.has(shellId)) continue
      } else if (!busy) {
        const started = toMillis(message.time?.created)
        if (started > 0 && now - started > SHELL_STALE_MS) continue
      }
      activities.push({
        kind: "shell",
        key: message.id,
        label: message.command ?? "shell",
        sessionId: message.shellID ?? message.id,
        shellId,
        status: message.status,
        started: toMillis(message.time?.created) || undefined,
        detail: message.description ?? message.command,
      })
    }
    if (message.type !== "assistant") continue
    for (const block of message.content ?? []) {
      if (block.type !== "tool") continue
      const status = block.state?.status ?? "running"
      if (status !== "running" && status !== "streaming" && status !== "pending") continue
      if (!busy) {
        // OpenCode reports detached work as jobs. A cached foreground tool
        // cannot still be running after an idle turn with a current job list.
        if (options.jobs) continue
        const started = toMillis(block.time?.created) || toMillis(message.time?.created)
        if (started > 0 && now - started > TOOL_STALE_MS) continue
        // A live tool without a timestamp while the turn already ended is a
        // leftover from a lost update.
        if (started === 0) continue
      }
      activities.push({
        kind: "tool",
        key: `${message.id}:${block.id}`,
        label: block.name || "tool",
        sessionId: block.id,
        status,
        started: toMillis(block.time?.created) || toMillis(message.time?.created) || undefined,
        detail: toolDetail(block.state?.input),
        error: block.state?.error?.message,
      })
    }
  }

  for (const child of children) {
    if (!sessionBusy(child) || jobChildIds.has(child.id)) continue
    activities.push({
      kind: "subagent",
      key: child.id,
      label: child.title?.trim() || child.agent || "subagent",
      sessionId: child.id,
      started: toMillis(child.time?.busy) || toMillis(child.time?.created) || undefined,
      detail: child.agent ? `agent: ${child.agent}` : undefined,
    })
  }

  for (const job of jobs) {
    activities.push({
      kind: "job",
      key: job.id,
      jobId: job.id,
      label: job.title || job.command || job.description || job.kind,
      status: job.status,
      started: job.time?.started,
      detail: job.command || job.description || job.path || job.agent,
    })
  }
  return activities
}

/** Uses the workspace's live state for the selected drawer row. */
export function sessionBusyForDrawer(session: SessionInfo, selected: boolean, liveBusy?: boolean): boolean {
  return selected && liveBusy !== undefined ? liveBusy : sessionBusy(session)
}

export type ContextUsage = {
  tokens: number
  limit?: number
  percent?: number
}

export function contextUsage(messages: SessionMessage[], model: ModelInfo | undefined): ContextUsage | undefined {
  for (let index = messages.length - 1; index >= 0; index -= 1) {
    const message = messages[index]
    if (!message || message.type !== "assistant" || !message.tokens) continue
    const tokens =
      (message.tokens.input ?? 0) +
      (message.tokens.output ?? 0) +
      (message.tokens.reasoning ?? 0) +
      (message.tokens.cache?.read ?? 0) +
      (message.tokens.cache?.write ?? 0)
    if (tokens <= 0) continue
    const limit = model?.limit?.context
    return {
      tokens,
      ...(limit ? { limit, percent: Math.round((tokens / limit) * 100) } : {}),
    }
  }
  return undefined
}

export function formatTokens(value: number): string {
  if (value >= 1_000_000) return `${(value / 1_000_000).toFixed(1)}m`
  if (value >= 10_000) return `${Math.round(value / 1_000)}k`
  if (value >= 1_000) return `${(value / 1_000).toFixed(1)}k`
  return String(value)
}

export function lastMessageAt(messages: SessionMessage[]): number {
  const last = messages[messages.length - 1]
  return toMillis(last?.time?.created)
}

/**
 * Marks a session as finished locally so the header, activity pill and stop
 * button disappear immediately after the user stops a turn, even if the
 * follow-up refresh fails.
 */
export function markSessionStopped(session: SessionInfo, now = Date.now()): SessionInfo {
  return {
    ...session,
    outcome: "cancelled",
    time: { ...session.time, busy: toMillis(session.time?.busy), idle: now },
  }
}
