// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useState } from "react"
import { Button } from "@/components/ui/button"
import { Badge } from "@/components/ui/badge"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Switch } from "@/components/ui/switch"
import { Separator } from "@/components/ui/separator"
import { ScrollArea } from "@/components/ui/scroll-area"
import { Textarea } from "@/components/ui/textarea"
import { Dialog, DialogContent, DialogHeader, DialogTitle, DialogTrigger } from "@/components/ui/dialog"
import { ChevronRight, FileCode, TriangleAlert, Upload } from "lucide-react"
import {
  SOAP_PRESETS,
  actionError,
  bodyPaths,
  parseTemplate,
  renderEnvelope,
  withRestToSoap,
  type SoapVersion,
} from "@/lib/rest-to-soap"
import { parseWsdl, type WsdlOperation, type WsdlParseResult } from "@/lib/wsdl-parser"
import type { CustomEditorProps } from "../flow/plugin-config-panel"

function preview(envelope: string, sample: string, escape: boolean): string {
  if (!envelope) return "(no envelope)"
  let body: unknown
  try {
    body = sample.trim() ? JSON.parse(sample) : undefined
  } catch {
    return "(the sample is not JSON)"
  }
  const out = renderEnvelope(envelope, body, escape)
  return "error" in out ? `(${out.error})` : out.xml
}

export default function RestToSoapEditor({ config, onChange, readOnly }: CustomEditorProps) {
  const envelope = typeof config.envelope === "string" ? config.envelope : ""
  const version: SoapVersion = config.soap_version === "1.2" ? "1.2" : "1.1"
  const action = typeof config.soap_action === "string" ? config.soap_action : ""
  const charset = typeof config.charset === "string" ? config.charset : ""
  const escape = config.escape !== false
  const preserveQuery = config.preserve_query === true
  const [sample, setSample] = useState("")
  const [wsdlOpen, setWsdlOpen] = useState(false)
  const [wsdlText, setWsdlText] = useState("")
  const [wsdl, setWsdl] = useState<WsdlParseResult | null | undefined>(undefined)

  const update = (changes: Record<string, unknown>) => onChange(withRestToSoap(config, changes))
  const parsed = envelope ? parseTemplate(envelope) : null
  const envelopeError = parsed && "error" in parsed ? parsed.error : null
  const badAction = action ? actionError(action) : null
  const paths = bodyPaths(envelope)

  const applyOperation = (op: WsdlOperation) => {
    update({ envelope: op.envelope, soap_version: op.soapVersion, soap_action: op.soapAction ?? "" })
    setWsdlOpen(false)
  }

  return (
    <ScrollArea className="flex-1">
      <div className="p-4 space-y-4">
        <div className="flex items-center gap-2">
          <FileCode className="h-4 w-4 text-purple-500" />
          <span className="text-sm font-semibold">REST to SOAP</span>
          <Badge variant="secondary" className="text-[9px]">rest-to-soap</Badge>
          <div className="flex-1" />
          <Dialog open={wsdlOpen} onOpenChange={setWsdlOpen}>
            <DialogTrigger asChild>
              <Button variant="outline" size="sm" className="h-7 text-xs gap-1" disabled={readOnly}>
                <Upload className="h-3.5 w-3.5" />
                WSDL
              </Button>
            </DialogTrigger>
            <DialogContent className="max-w-2xl">
              <DialogHeader>
                <DialogTitle>Import from WSDL</DialogTitle>
              </DialogHeader>
              <div className="space-y-3">
                <Textarea
                  aria-label="WSDL"
                  value={wsdlText}
                  onChange={(e) => setWsdlText(e.target.value)}
                  placeholder="Paste WSDL XML here..."
                  rows={12}
                  className="font-mono text-xs"
                />
                <Button onClick={() => setWsdl(parseWsdl(wsdlText))} className="w-full" disabled={!wsdlText.trim()}>
                  Parse WSDL
                </Button>
                {wsdl === null && <p className="text-xs text-destructive">Failed to parse WSDL. Check the XML format.</p>}
                {wsdl && (
                  <div className="space-y-1">
                    <p className="text-sm font-medium">
                      Service: {wsdl.serviceName} ({wsdl.operations.length} operations)
                    </p>
                    {wsdl.operations.map((op) => (
                      <button
                        key={JSON.stringify([op.binding, op.name, op.inputMessage])}
                        type="button"
                        className="w-full text-left p-2 rounded-md hover:bg-accent text-sm flex items-center gap-2"
                        onClick={() => applyOperation(op)}
                      >
                        <Badge variant="outline" className="text-[10px]">{op.name}</Badge>
                        <span className="text-xs text-muted-foreground">SOAP {op.soapVersion} · {op.binding} {op.soapAction}</span>
                        <ChevronRight className="h-3 w-3 ml-auto" />
                      </button>
                    ))}
                  </div>
                )}
              </div>
            </DialogContent>
          </Dialog>
        </div>

        <p className="text-xs text-muted-foreground">
          The API Gateway sends the upstream a POST with the envelope below in place of the client&apos;s request. Add
          the <strong>xml-json</strong> policy to answer the client with JSON.
        </p>

        <div className="space-y-1.5">
          <Label className="text-[10px] uppercase tracking-wider text-muted-foreground font-semibold">Presets</Label>
          <div className="grid gap-1.5">
            {SOAP_PRESETS.map((p) => (
              <button
                key={p.id}
                type="button"
                className="text-left rounded-md border px-3 py-2 hover:bg-accent/50 disabled:opacity-50"
                disabled={readOnly}
                onClick={() => {
                  update({ envelope: p.envelope, soap_version: p.soapVersion, soap_action: p.soapAction ?? "" })
                  setSample(p.sampleInput)
                }}
              >
                <span className="text-xs font-medium">{p.name}</span>
                <span className="block text-[10px] text-muted-foreground">{p.description}</span>
              </button>
            ))}
          </div>
        </div>

        <Separator />

        <div className="space-y-1.5">
          <Label className="text-xs">SOAP version</Label>
          <div className="flex gap-1.5">
            {(["1.1", "1.2"] as const).map((v) => (
              <Button
                key={v}
                type="button"
                size="sm"
                variant={version === v ? "default" : "outline"}
                aria-pressed={version === v}
                className="h-7 text-xs"
                disabled={readOnly}
                onClick={() => update({ soap_version: v })}
              >
                SOAP {v}
              </Button>
            ))}
          </div>
          <p className="text-[10px] text-muted-foreground">
            {version === "1.1"
              ? "Content-Type text/xml, the action in the SOAPAction header."
              : "Content-Type application/soap+xml, the action as its action parameter."}{" "}
            The client&apos;s own SOAPAction is never sent.
          </p>
        </div>

        <div className="space-y-1.5">
          <Label htmlFor="soap-action" className="text-xs">SOAP action</Label>
          <Input
            id="soap-action"
            value={action}
            onChange={(e) => update({ soap_action: e.target.value })}
            placeholder="http://example.com/service/GetUser"
            className="h-8 text-xs font-mono"
            disabled={readOnly}
          />
          {badAction && <p role="alert" className="text-[10px] text-destructive">SOAP action: {badAction}</p>}
        </div>

        <div className="space-y-1.5">
          <Label htmlFor="soap-envelope" className="text-xs">Envelope</Label>
          <textarea
            id="soap-envelope"
            value={envelope}
            onChange={(e) => update({ envelope: e.target.value })}
            className="w-full h-56 rounded-md border bg-muted/50 p-3 font-mono text-xs focus:outline-none focus:ring-2 focus:ring-ring resize-y"
            spellCheck={false}
            disabled={readOnly}
          />
          {envelopeError && <p role="alert" className="text-[10px] text-destructive">Envelope: {envelopeError}</p>}
          <p className="text-[10px] text-muted-foreground">
            <code>{"${$.customer.id}"}</code> reads the JSON body (<code>{"${$.items[0].sku}"}</code>,{" "}
            <code>{"${$['a b']}"}</code>); <code>$arg_id</code>, <code>$http_x_tenant</code> and{" "}
            <code>{"${ctx_name ?? default}"}</code> read the gateway&apos;s variables; <code>$$</code> writes a dollar
            sign. Gravitee&apos;s <code>{"{#jsonPath(#request.content, '$.id')}"}</code> is read too.
          </p>
          {paths.length > 0 && (
            <p className="text-[10px] text-muted-foreground">
              Reads the JSON body ({paths.join(", ")}): a request without one, or whose body is not JSON, is refused
              with 400.
            </p>
          )}
        </div>

        <div className="space-y-2">
          <div className="flex items-center justify-between">
            <Label htmlFor="soap-escape" className="text-xs">Escape values for XML</Label>
            <Switch
              id="soap-escape"
              checked={escape}
              onCheckedChange={(on) => update({ escape: on })}
              disabled={readOnly}
            />
          </div>
          {!escape && (
            <p role="alert" className="flex items-start gap-1.5 text-[10px] text-amber-600 dark:text-amber-400">
              <TriangleAlert className="h-3 w-3 mt-0.5 shrink-0" />
              Values are written as they are: a client can then add elements to the envelope (XML injection). Turn
              escaping off only for values that hold trusted XML.
            </p>
          )}
          <div className="flex items-center justify-between">
            <Label htmlFor="soap-query" className="text-xs">Keep the query string</Label>
            <Switch
              id="soap-query"
              checked={preserveQuery}
              onCheckedChange={(on) => update({ preserve_query: on })}
              disabled={readOnly}
            />
          </div>
          <p className="text-xs text-muted-foreground">The envelope is sent as UTF-8.</p>
          {charset && charset.toLowerCase() !== "utf-8" && (
            <div role="alert" className="flex items-center gap-2 text-xs text-destructive">
              <span>Unsupported charset {charset}: the gateway refuses it.</span>
              <Button type="button" size="sm" variant="outline" className="h-6 text-xs" disabled={readOnly} onClick={() => update({ charset: "" })}>
                Use UTF-8
              </Button>
            </div>
          )}
        </div>

        <Separator />

        <div className="space-y-1.5">
          <Label className="text-xs">Preview</Label>
          <Textarea
            aria-label="Sample JSON body"
            value={sample}
            onChange={(e) => setSample(e.target.value)}
            placeholder='{"id": "123"}'
            rows={3}
            className="font-mono text-[11px]"
          />
          <pre
            data-testid="soap-preview"
            className="rounded-md border bg-muted/30 p-2 font-mono text-[11px] whitespace-pre-wrap break-words max-h-64 overflow-auto"
          >
            {preview(envelope, sample, escape)}
          </pre>
        </div>
      </div>
    </ScrollArea>
  )
}
