// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0
import {describe,it,expect,vi,beforeEach} from "vitest"
import {act,render,screen,fireEvent,waitFor} from "@testing-library/react"
import TracingContent from "@/app/(dashboard)/settings/tracing/page"

const mocks=vi.hoisted(()=>({tab:"traces",test:vi.fn(),read:vi.fn(),save:vi.fn(),status:vi.fn()}))
vi.mock("next/navigation",()=>({useSearchParams:()=>new URLSearchParams({subtab:mocks.tab}),useRouter:()=>({replace:vi.fn()})}))
vi.mock("next-intl",()=>({useTranslations:()=> (s:string)=>s}))
vi.mock("sonner",()=>({toast:{success:vi.fn(),error:vi.fn()}}))
vi.mock("@/lib/api-client", async(orig)=>({...await orig<typeof import("@/lib/api-client")>(),api:{getTracingStatus:async()=>null,getAnalyticsBackendStatus:mocks.status,getSetting:mocks.read,testElasticsearchConnection:mocks.test,switchMetricsBackend:mocks.save}}))
import {ApiError} from "@/lib/api-client"

vi.stubGlobal("ResizeObserver",class { observe(){} unobserve(){} disconnect(){} })
describe("connection test on each tab",()=>{
 beforeEach(()=>{
  vi.clearAllMocks()
  mocks.tab="traces"
  mocks.status.mockResolvedValue({trace_backend:"elasticsearch",metrics_backend:"elasticsearch"})
  mocks.read.mockResolvedValue({trace_backend:{type:"elasticsearch",elasticsearch:{addresses:["http://traces.invalid"]}},metrics_backend:{type:"elasticsearch",elasticsearch:{addresses:["http://metrics.invalid"]}}})
  mocks.test.mockResolvedValue({ok:true,message:"Trace server succeeded"})
 })
 it("uses the displayed address and slot",async()=>{
  const {rerender}=render(<TracingContent/>)
  await screen.findByDisplayValue("http://traces.invalid")
  fireEvent.click(screen.getByText("testConnection"))
  await screen.findByText("Trace server succeeded")
  expect(mocks.test).toHaveBeenLastCalledWith(expect.objectContaining({slot:"trace",addresses:["http://traces.invalid"]}))
  mocks.tab="metrics";rerender(<TracingContent/>)
  await screen.findByDisplayValue("http://metrics.invalid")
  fireEvent.click(screen.getByText("testConnection"))
  await waitFor(()=>expect(mocks.test).toHaveBeenLastCalledWith(expect.objectContaining({slot:"metrics",addresses:["http://metrics.invalid"]})))
 })
 it("does not show the trace test result for a different metrics server",async()=>{
  const {rerender}=render(<TracingContent/>)
  await screen.findByDisplayValue("http://traces.invalid")
  fireEvent.click(screen.getByText("testConnection"))
  await screen.findByText("Trace server succeeded")
  mocks.tab="metrics";rerender(<TracingContent/>)
  await screen.findByDisplayValue("http://metrics.invalid")
  expect(screen.queryByText("Trace server succeeded")).toBeNull()
 })
 it("ignores a trace result delivered after switching to metrics",async()=>{
  let resolveTest!:(result:{ok:boolean;message:string})=>void
  const pending=new Promise<{ok:boolean;message:string}>(resolve=>{resolveTest=resolve})
  mocks.test.mockReturnValueOnce(pending)
  const {rerender}=render(<TracingContent/>)
  await screen.findByDisplayValue("http://traces.invalid")
  fireEvent.click(screen.getByText("testConnection"))
  mocks.tab="metrics";rerender(<TracingContent/>)
  await screen.findByDisplayValue("http://metrics.invalid")
  await act(async()=>{resolveTest({ok:true,message:"Previous server succeeded"});await pending})
  expect(screen.queryByText("Previous server succeeded")).toBeNull()
 })
 it("reloads the winning configuration after a conflict",async()=>{
  mocks.tab="metrics"
  mocks.status.mockResolvedValue({trace_backend:"postgresql",metrics_backend:"postgresql"})
  mocks.read.mockResolvedValueOnce({metrics_backend:{type:"postgresql"}})
  mocks.save.mockRejectedValueOnce(new ApiError("conflict",409))
  render(<TracingContent/>)
  fireEvent.click(await screen.findByDisplayValue("elasticsearch"))
  fireEvent.click(screen.getByText("apply"))
  await screen.findByDisplayValue("http://metrics.invalid")
  expect(mocks.read).toHaveBeenCalledTimes(2)
 })
})

