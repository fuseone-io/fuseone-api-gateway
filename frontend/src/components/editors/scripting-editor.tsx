// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useEffect, useMemo, useRef, useState } from "react"
import { EditorView, keymap, placeholder as editorPlaceholder, lineNumbers, highlightActiveLineGutter } from "@codemirror/view"
import { EditorState, Compartment } from "@codemirror/state"
import { defaultKeymap, history, historyKeymap } from "@codemirror/commands"
import { syntaxHighlighting, defaultHighlightStyle, bracketMatching } from "@codemirror/language"
import { javascript } from "@codemirror/lang-javascript"
import { autocompletion, type CompletionContext, type CompletionResult } from "@codemirror/autocomplete"
import { searchKeymap } from "@codemirror/search"
import { Button } from "@/components/ui/button"
import { Badge } from "@/components/ui/badge"
import { ScrollArea } from "@/components/ui/scroll-area"
import { BookOpen, Check, ChevronRight, Code2, FileCode, Plus, TriangleAlert } from "lucide-react"
import { SCRIPT_COMPLETIONS } from "@/lib/script-completions"
import {
  SCRIPT_CATEGORIES,
  SCRIPT_LIBRARY,
  SCRIPT_PHASES,
  SCRIPT_STARTER,
  addPhase,
  declaredPhases,
  type ScriptSnippet,
} from "@/lib/script-library"
import { PLUGIN_FORM_REGISTRY, type PluginFormDef } from "@/lib/plugin-forms"
import { PluginFormRenderer } from "../flow/plugin-form-renderer"
import type { CustomEditorProps } from "../flow/plugin-config-panel"

const scriptCompletion = (context: CompletionContext): CompletionResult | null => {
  const word = context.matchBefore(/[\w.]*/)
  if (!word || (word.from === word.to && !context.explicit)) return null
  const text = word.text.toLowerCase()
  const options = SCRIPT_COMPLETIONS.filter((c) => c.label.toLowerCase().includes(text)).map((c) => ({
    label: c.label,
    type: c.type,
    detail: c.detail,
    info: c.info,
  }))
  if (options.length === 0) return null
  return { from: word.from, options, validFor: /^[\w.]*$/ }
}

export const editorTheme = EditorView.theme({
  "&": { backgroundColor: "hsl(var(--muted))", color: "hsl(var(--foreground))", fontSize: "13px", height: "100%" },
  ".cm-content": { fontFamily: "ui-monospace, 'Cascadia Code', 'Source Code Pro', Menlo, monospace", padding: "8px 0" },
  ".cm-gutters": { backgroundColor: "hsl(var(--muted))", color: "hsl(var(--muted-foreground))", border: "none", minWidth: "40px" },
  ".cm-activeLineGutter": { backgroundColor: "hsl(var(--accent))" },
  ".cm-activeLine": { backgroundColor: "hsl(var(--accent) / 0.3)" },
  ".cm-selectionBackground": { backgroundColor: "hsl(var(--primary) / 0.2) !important" },
  "&.cm-focused .cm-selectionBackground": { backgroundColor: "hsl(var(--primary) / 0.3) !important" },
  ".cm-cursor": { borderLeftColor: "hsl(var(--foreground))" },
  ".cm-tooltip": { backgroundColor: "hsl(var(--popover))", border: "1px solid hsl(var(--border))", borderRadius: "6px" },
  ".cm-tooltip-autocomplete ul li": { padding: "2px 8px" },
  ".cm-tooltip-autocomplete ul li[aria-selected]": { backgroundColor: "hsl(var(--accent))" },
}, { dark: false })

/** The script form without its source, which the code editor holds. */
function optionsForm(): PluginFormDef | undefined {
  const def = PLUGIN_FORM_REGISTRY.script
  if (!def) return undefined
  return {
    ...def,
    groups: def.groups.map((g) => ({ ...g, fields: g.fields.filter((f) => f.key !== "source") })),
  }
}

function sourceOf(config: Record<string, unknown>): string {
  return typeof config.source === "string" ? config.source : ""
}

/** Editor for the `script` plugin: JavaScript with a function per phase. */
export default function ScriptEditor({ config, onChange, readOnly }: CustomEditorProps) {
  const editorRef = useRef<HTMLDivElement>(null)
  const viewRef = useRef<EditorView | null>(null)
  const readOnlyComp = useRef(new Compartment())
  // The listener is made once: it reads the latest configuration here.
  const latest = useRef({ config, onChange })
  latest.current = { config, onChange }
  const [showLibrary, setShowLibrary] = useState(false)
  const [libraryFilter, setLibraryFilter] = useState<string>("all")

  const source = sourceOf(config)
  const { phases, unreachable } = useMemo(() => declaredPhases(source), [source])
  const form = useMemo(optionsForm, [])

  const setSource = (next: string) => {
    const view = viewRef.current
    if (view && view.state.doc.toString() !== next) {
      // the update listener saves it
      view.dispatch({ changes: { from: 0, to: view.state.doc.length, insert: next } })
    } else if (!view) {
      latest.current.onChange({ ...latest.current.config, source: next })
    }
  }

  useEffect(() => {
    if (!editorRef.current || viewRef.current) return
    const updateListener = EditorView.updateListener.of((update) => {
      if (!update.docChanged) return
      const { config: current, onChange: save } = latest.current
      const doc = update.state.doc.toString()
      if (doc !== sourceOf(current)) save({ ...current, source: doc })
    })
    const state = EditorState.create({
      doc: source,
      extensions: [
        lineNumbers(),
        highlightActiveLineGutter(),
        history(),
        bracketMatching(),
        syntaxHighlighting(defaultHighlightStyle),
        javascript(),
        autocompletion({ override: [scriptCompletion], activateOnTyping: true }),
        keymap.of([...defaultKeymap, ...historyKeymap, ...searchKeymap]),
        editorPlaceholder(SCRIPT_STARTER),
        editorTheme,
        readOnlyComp.current.of(EditorView.editable.of(!readOnly)),
        updateListener,
        EditorView.lineWrapping,
      ],
    })
    viewRef.current = new EditorView({ state, parent: editorRef.current })
    return () => {
      viewRef.current?.destroy()
      viewRef.current = null
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])

  // A source changed elsewhere (another tab, an undo of the flow) shows here.
  useEffect(() => {
    const view = viewRef.current
    if (view && view.state.doc.toString() !== source) {
      view.dispatch({ changes: { from: 0, to: view.state.doc.length, insert: source } })
    }
  }, [source])

  useEffect(() => {
    viewRef.current?.dispatch({
      effects: readOnlyComp.current.reconfigure(EditorView.editable.of(!readOnly)),
    })
  }, [readOnly])

  const insertSnippet = (snippet: ScriptSnippet) => {
    setSource(snippet.code)
    setShowLibrary(false)
  }

  const filteredSnippets =
    libraryFilter === "all" ? SCRIPT_LIBRARY : SCRIPT_LIBRARY.filter((s) => s.category === libraryFilter)

  return (
    <div className="flex flex-col h-full">
      <div className="flex flex-wrap items-center gap-2 px-3 py-2 border-b">
        <Code2 className="h-4 w-4 text-muted-foreground" />
        <span className="text-xs font-medium">Script (JavaScript)</span>
        <div className="flex-1" />
        {SCRIPT_PHASES.map((p) => {
          const declared = phases.includes(p.name)
          const blocked = unreachable.includes(p.name)
          return (
            <Button
              key={p.name}
              data-testid={`script-phase-${p.name}`}
              data-declared={declared ? "true" : "false"}
              variant={declared ? "secondary" : "outline"}
              size="sm"
              className="h-7 text-xs gap-1"
              title={blocked ? `Replace the existing ${p.name} binding first` : declared ? `${p.signature} is declared` : `Add ${p.signature}: ${p.description}`}
              disabled={readOnly || declared || blocked}
              onClick={() => setSource(addPhase(source, p.name))}
            >
              {declared ? <Check className="h-3.5 w-3.5" /> : <Plus className="h-3.5 w-3.5" />}
              {p.label}
            </Button>
          )
        })}
        <Button
          variant={showLibrary ? "secondary" : "outline"}
          size="sm"
          className="h-7 text-xs gap-1"
          onClick={() => setShowLibrary(!showLibrary)}
        >
          <BookOpen className="h-3.5 w-3.5" />
          Library
        </Button>
      </div>

      {unreachable.length > 0 && (
        <div role="alert" className="flex items-start gap-2 px-3 py-2 border-b text-xs text-amber-600 dark:text-amber-400">
          <TriangleAlert className="h-3.5 w-3.5 mt-0.5 shrink-0" />
          <span>
            Top-level const or let declarations for {unreachable.join(", ")} do not create gateway callbacks.
            Replace the declaration with a global function, e.g.{" "}
            <code>function {SCRIPT_PHASES.find(p => p.name === unreachable[0])?.signature} {"{ }"}</code>.
          </span>
        </div>
      )}

      <div className="flex flex-1 min-h-[240px]">
        <div className="flex-1 min-w-0">
          <div ref={editorRef} className="h-full overflow-auto rounded-none border-0" />
        </div>

        {showLibrary && (
          <div className="w-64 border-l flex flex-col shrink-0">
            <div className="px-3 py-2 border-b">
              <h4 className="text-xs font-semibold mb-2">Script Library</h4>
              <div className="flex flex-wrap gap-1">
                <Badge
                  variant={libraryFilter === "all" ? "default" : "outline"}
                  className="text-[10px] cursor-pointer"
                  onClick={() => setLibraryFilter("all")}
                >
                  All
                </Badge>
                {Object.entries(SCRIPT_CATEGORIES).map(([key, cat]) => (
                  <Badge
                    key={key}
                    variant={libraryFilter === key ? "default" : "outline"}
                    className="text-[10px] cursor-pointer"
                    onClick={() => setLibraryFilter(key)}
                  >
                    {cat.label}
                  </Badge>
                ))}
              </div>
            </div>
            <ScrollArea className="flex-1">
              <div className="p-2 space-y-1">
                {filteredSnippets.map((snippet) => (
                  <button
                    key={snippet.id}
                    className="w-full text-left rounded-md p-2 hover:bg-accent transition-colors group"
                    onClick={() => insertSnippet(snippet)}
                    disabled={readOnly}
                  >
                    <div className="flex items-center gap-1.5">
                      <FileCode className="h-3.5 w-3.5 text-muted-foreground shrink-0" />
                      <span className="text-xs font-medium truncate">{snippet.title}</span>
                      <ChevronRight className="h-3 w-3 text-muted-foreground ml-auto opacity-0 group-hover:opacity-100" />
                    </div>
                    <p className="text-[10px] text-muted-foreground mt-0.5 line-clamp-2">{snippet.description}</p>
                    <p className="text-[10px] text-muted-foreground mt-0.5">{snippet.phases.join(" · ")}</p>
                  </button>
                ))}
              </div>
            </ScrollArea>
          </div>
        )}
      </div>

      {form && (
        <div className="border-t">
          <PluginFormRenderer formDef={form} config={config} onChange={onChange} readOnly={readOnly} />
        </div>
      )}
    </div>
  )
}
