import { describe, expect, test } from "bun:test"
import { directoryInputSuffix, directoryQuery, matchDirectories } from "@/features/sessions/directoryInput"

describe("directory picker input", () => {
  test("keeps the home prefix outside the editable suffix", () => {
    expect(directoryInputSuffix("~/code/app", "/home/user")).toBe("code/app")
    expect(directoryInputSuffix("/home/user/code/app", "/home/user")).toBe("code/app")
    expect(directoryInputSuffix("/tmp/outside", "/home/user")).toBe("/tmp/outside")
  })

  test("builds a parent lookup for live suggestions", () => {
    expect(directoryQuery("code/ap")).toEqual({ path: "~/code/ap", parent: "~/code/", fragment: "ap" })
    expect(directoryQuery("../escape")).toBeUndefined()
    expect(directoryQuery("")).toBeUndefined()
  })

  test("prioritizes prefix matches and limits the list", () => {
    const entries = Array.from({ length: 12 }, (_, index) => ({
      name: index === 0 ? "app" : `other-${index}`,
      path: `/home/user/${index}`,
      relative: index === 0 ? "app" : `other-${index}`,
    }))
    const result = matchDirectories(entries, "ap")
    expect(result[0]?.name).toBe("app")
    expect(result).toHaveLength(1)
  })
})
