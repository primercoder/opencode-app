import type { DirectoryEntry } from "@/opencode/client"

export function directoryInputSuffix(input: string, home: string | undefined): string {
  if (input.startsWith("~/")) return input.slice(2)
  if (input === "~") return ""
  if (home) {
    const root = home.replace(/\\/g, "/").replace(/\/$/, "")
    const path = input.replace(/\\/g, "/")
    if (path === root) return ""
    if (path.startsWith(root + "/")) return path.slice(root.length + 1)
  }
  return input
}

export function directoryQuery(input: string) {
  const value = input.trim()
  if (!value || value.startsWith("/") || value.split("/").includes("..")) return undefined
  const slash = value.lastIndexOf("/")
  return {
    path: "~/" + value,
    parent: "~/" + value.slice(0, slash + 1),
    fragment: value.slice(slash + 1),
  }
}

export function matchDirectories(entries: DirectoryEntry[], fragment: string): DirectoryEntry[] {
  const query = fragment.toLowerCase()
  const prefix: DirectoryEntry[] = []
  const other: DirectoryEntry[] = []
  for (const entry of entries) {
    const name = entry.name.toLowerCase()
    if (name.startsWith(query)) prefix.push(entry)
    else if (name.includes(query)) other.push(entry)
  }
  return [...prefix, ...other].slice(0, 8)
}
