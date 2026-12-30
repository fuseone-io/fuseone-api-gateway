// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from "vitest"
import { createTranslator, IntlErrorCode } from "next-intl"
import en from "@/i18n/messages/en.json"
import ptBR from "@/i18n/messages/pt-BR.json"

type Tree = { [key: string]: string | Tree }

function leaves(tree: Tree, path: string[] = [], out = new Map<string, string>()) {
  for (const [key, value] of Object.entries(tree)) {
    if (typeof value === "string") out.set([...path, key].join("."), value)
    else leaves(value, [...path, key], out)
  }
  return out
}

// The arguments and tags a message takes: the two languages must agree on
// them, or a value or a link goes missing in one of them.
function slots(message: string): string[] {
  const found = new Set<string>()
  let i = 0
  const parse = (end: string) => {
    while (i < message.length && message[i] !== end) {
      const c = message[i]
      if (c === "'") {
        const close = message.indexOf("'", i + 1)
        i = close < 0 ? message.length : close + 1
      } else if (c === "<") {
        const tag = /^<\/?([A-Za-z]\w*)>/.exec(message.slice(i))
        if (tag) found.add(`<${tag[1]}>`)
        i += tag ? tag[0].length : 1
      } else if (c === "{") {
        i++
        const head = /^\s*(\w+)\s*(?:,\s*(\w+)\s*)?/.exec(message.slice(i))!
        found.add(head[1])
        i += head[0].length
        if (head[2] && ["plural", "select", "selectordinal"].includes(head[2])) {
          i++ // the comma before the branches
          for (;;) {
            const key = /^\s*(=?\w+)\s*/.exec(message.slice(i))
            if (!key || message[i + key[0].length] !== "{") break
            i += key[0].length + 1
            parse("}")
            i++
          }
          while (i < message.length && message[i] !== "}") i++
        } else {
          while (i < message.length && message[i] !== "}") i++
        }
        i++
      } else {
        i++
      }
    }
  }
  parse("\u0000")
  return [...found].sort()
}

const catalogs = [
  ["en", en],
  ["pt-BR", ptBR],
] as const

describe.each(catalogs)("%s messages", (locale, messages) => {
  it("all parse", () => {
    const broken: string[] = []
    const t = createTranslator({
      locale,
      messages,
      onError: (e) => {
        if (e.code === IntlErrorCode.INVALID_MESSAGE) broken.push(e.message)
      },
      getMessageFallback: ({ key }) => key,
    })
    for (const key of leaves(messages).keys()) {
      try {
        ;(t as unknown as (key: string) => string)(key)
      } catch {
        // missing values for placeholders are not what this test looks for
      }
    }
    expect(broken).toEqual([])
  })

  it("never names the gateway's engine", () => {
    const named = [...leaves(messages)].filter(([, text]) => /apisix/i.test(text))
    expect(named).toEqual([])
  })
})

describe("the two languages", () => {
  const english = leaves(en)
  const portuguese = leaves(ptBR)

  it("have the same messages", () => {
    expect([...portuguese.keys()].sort()).toEqual([...english.keys()].sort())
  })

  it("take the same values and tags in each message", () => {
    const differ = [...english].filter(
      ([key, text]) => JSON.stringify(slots(text)) !== JSON.stringify(slots(portuguese.get(key) ?? "")),
    )
    expect(differ.map(([key]) => key)).toEqual([])
  })

  it("translate every message", () => {
    // Brand names, units and technical terms may stay the same; sentences may not.
    const words = (text: string) => text.replace(/\{[^}]*\}/g, "").match(/\p{L}+/gu)?.length ?? 0
    const same = [...english].filter(([key, text]) => words(text) >= 3 && portuguese.get(key) === text)
    expect(same.map(([key]) => key)).toEqual([])
  })

  it("find the slots of a message", () => {
    expect(slots("Hello, {name}")).toEqual(["name"])
    expect(slots("{count, plural, one {# plan} other {# plans}} for <b>{api}</b>")).toEqual(["<b>", "api", "count"])
    expect(slots("Use the '{'braces'}'")).toEqual([])
  })
})
