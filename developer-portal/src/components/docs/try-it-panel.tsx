// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client";

import { useId, useState } from "react";
import { Play, Loader2, Copy, Check } from "lucide-react";
import { useTranslations } from "next-intl";
import { toast } from "sonner";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Badge } from "@/components/ui/badge";
import type { ParsedEndpoint } from "@/lib/openapi-parser";

interface TryItResponse {
  status: number;
  statusText: string;
  headers: Record<string, string>;
  body: string;
  duration: number;
}

interface TryItProps {
  endpoint: ParsedEndpoint;
  baseUrl: string;
}

export function TryItPanel(props: TryItProps) {
  // A different operation must start with fresh fields and no old response.
  const { baseUrl, endpoint } = props;
  const operation = JSON.stringify([baseUrl, endpoint.method, endpoint.path]);
  return <TryItForm key={operation} {...props} />;
}

function TryItForm({ endpoint, baseUrl }: TryItProps) {
  const t = useTranslations("tryIt");
  const keyId = useId();
  // The dedicated key field is the only source of the apikey header.
  const fields = endpoint.parameters.filter(
    (p) => p.in !== "header" || p.name.toLowerCase() !== "apikey",
  );
  const [headerValues, setHeaderValues] = useState<Record<string, string>>({});

  const [params, setParams] = useState<Record<string, string>>(() => {
    const initial: Record<string, string> = {};
    for (const p of fields) {
      if (p.in !== "header") initial[p.name] = (p.example as string) || "";
    }
    return initial;
  });
  const [body, setBody] = useState(() => {
    const example =
      endpoint.requestBody?.content?.["application/json"]?.example;
    return example ? JSON.stringify(example, null, 2) : "";
  });
  const [apiKey, setApiKey] = useState("");
  const [response, setResponse] = useState<TryItResponse | null>(null);
  const [loading, setLoading] = useState(false);
  const [copied, setCopied] = useState(false);

  const buildUrl = () => {
    let url = baseUrl + endpoint.path;
    // Replace path params
    for (const p of endpoint.parameters.filter((p) => p.in === "path")) {
      url = url.replace(`{${p.name}}`, encodeURIComponent(params[p.name] || `{${p.name}}`));
    }
    // Add query params
    const query = endpoint.parameters
      .filter((p) => p.in === "query" && params[p.name])
      .map((p) => `${encodeURIComponent(p.name)}=${encodeURIComponent(params[p.name])}`)
      .join("&");
    if (query) url += `?${query}`;
    try {
      const target = new URL(url, document.baseURI);
      if (!["https:", "http:"].includes(target.protocol) || target.username || target.password) {
        return null;
      }
      target.hash = "";
      return target.href;
    } catch {
      return null;
    }
  };

  const destination = buildUrl();

  const handleSend = async () => {
    if (!destination || loading) return;
    setLoading(true);
    // Consume explicit header values once, even if the request fails.
    setApiKey("");
    setHeaderValues({});
    setResponse(null);
    const start = performance.now();

    try {
      const headers = new Headers({ "Content-Type": "application/json" });
      for (const [name, value] of Object.entries(headerValues)) {
        if (value) headers.set(name, value);
      }
      if (apiKey.trim()) headers.set("apikey", apiKey.trim());

      const res = await fetch(destination, {
        method: endpoint.method,
        headers,
        credentials: "omit",
        redirect: "error",
        body: ["POST", "PUT", "PATCH"].includes(endpoint.method) && body
          ? body
          : undefined,
      });

      const duration = Math.round(performance.now() - start);
      const text = await res.text();
      const respHeaders: Record<string, string> = {};
      res.headers.forEach((v, k) => { respHeaders[k] = v; });

      setResponse({
        status: res.status,
        statusText: res.statusText,
        headers: respHeaders,
        body: text,
        duration,
      });
    } catch (err) {
      const duration = Math.round(performance.now() - start);
      setResponse({
        status: 0,
        statusText: t("networkError"),
        headers: {},
        body: String(err),
        duration,
      });
    } finally {
      setLoading(false);
    }
  };

  const copyResponse = () => {
    if (!response) return;
    navigator.clipboard.writeText(response.body);
    setCopied(true);
    toast.success(t("copied"));
    setTimeout(() => setCopied(false), 2000);
  };

  const formatBody = (text: string) => {
    try {
      return JSON.stringify(JSON.parse(text), null, 2);
    } catch {
      return text;
    }
  };

  return (
    <div className="space-y-4 rounded-xl border bg-card p-5">
      <h4 className="text-sm font-semibold text-foreground">{t("title")}</h4>

      {/* API Key */}
      <div className="space-y-1.5">
        <Label htmlFor={keyId} className="text-xs">{t("apiKey")}</Label>
        <Input
          id={keyId}
          type="password"
          value={apiKey}
          onChange={(e) => setApiKey(e.target.value)}
          placeholder={t("enterKey")}
          autoComplete="off"
          className="h-8 text-xs font-mono"
        />
      </div>

      {/* Parameters */}
      {fields.map((p) => (
        <div key={`${p.in}-${p.name}`} className="space-y-1.5">
          <Label className="text-xs">
            {p.name}{" "}
            <span className="text-muted-foreground">({p.in})</span>
            {p.required && <span className="text-red-500"> *</span>}
          </Label>
          <Input
            autoComplete={p.in === "header" ? "off" : undefined}
            value={p.in === "header" ? (Object.hasOwn(headerValues, p.name) ? headerValues[p.name] : "") : params[p.name] || ""}
            onChange={(e) => {
              const value = e.target.value;
              if (p.in === "header") setHeaderValues({ ...headerValues, [p.name]: value });
              else setParams({ ...params, [p.name]: value });
            }}
            placeholder={p.description || p.schema?.type || t("value")}
            className="h-8 text-xs font-mono"
          />
        </div>
      ))}

      {/* Request body */}
      {["POST", "PUT", "PATCH"].includes(endpoint.method) && (
        <div className="space-y-1.5">
          <Label className="text-xs">{t("requestBody")}</Label>
          <textarea
            value={body}
            onChange={(e) => setBody(e.target.value)}
            rows={6}
            className="w-full rounded-md border bg-muted p-3 font-mono text-xs focus:outline-none focus:ring-2 focus:ring-ring"
            placeholder='{"key": "value"}'
          />
        </div>
      )}

      {/* Where the request and the key go */}
      <div className="space-y-1">
        <p className="text-xs font-medium text-muted-foreground">{t("destination")}</p>
        <code className="block break-all rounded-md bg-muted px-2 py-1 font-mono text-xs">
          {destination ?? t("invalidDestination")}
        </code>
      </div>

      {/* Send */}
      <Button
        onClick={handleSend}
        disabled={loading || !destination}
        className="w-full"
        size="sm"
      >
        {loading ? (
          <span className="flex items-center gap-2">
            <Loader2 className="h-3.5 w-3.5 animate-spin" />
            {t("sending")}
          </span>
        ) : (
          <span className="flex items-center gap-2">
            <Play className="h-3.5 w-3.5" />
            {t("send")}
          </span>
        )}
      </Button>

      {/* Response */}
      {response && (
        <div className="space-y-2">
          <div className="flex items-center justify-between">
            <div className="flex items-center gap-2">
              <Badge
                variant="outline"
                className={
                  response.status >= 200 && response.status < 300
                    ? "bg-emerald-500/10 text-emerald-600 border-emerald-500/30"
                    : response.status >= 400
                      ? "bg-red-500/10 text-red-600 border-red-500/30"
                      : "bg-amber-500/10 text-amber-600 border-amber-500/30"
                }
              >
                {response.status} {response.statusText}
              </Badge>
              <span className="text-xs text-muted-foreground">
                {t("duration", { ms: response.duration })}
              </span>
            </div>
            <Button variant="ghost" size="sm" aria-label={t("copyResponse")} onClick={copyResponse}>
              {copied ? (
                <Check className="h-3.5 w-3.5 text-emerald-500" />
              ) : (
                <Copy className="h-3.5 w-3.5" />
              )}
            </Button>
          </div>
          <pre className="max-h-80 overflow-auto rounded-lg bg-muted p-3 font-mono text-xs">
            {formatBody(response.body)}
          </pre>
        </div>
      )}
    </div>
  );
}
