// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { Suspense, useEffect, useRef, useState } from "react"
import { useRouter, useSearchParams } from "next/navigation"
import { Loader2, XCircle } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Card, CardContent } from "@/components/ui/card"
import { api } from "@/lib/api-client"
import { takeOAuthAttempt } from "@/lib/oauth-attempt"

export default function OAuthCallbackPage() {
  return (
    <Suspense fallback={
      <div className="flex min-h-svh flex-col items-center justify-center p-6">
        <Card className="w-full max-w-sm">
          <CardContent className="flex flex-col items-center gap-4 p-8 text-center">
            <Loader2 className="h-10 w-10 animate-spin text-primary" />
            <p className="text-sm text-muted-foreground">Loading...</p>
          </CardContent>
        </Card>
      </div>
    }>
      <OAuthCallbackContent />
    </Suspense>
  )
}

// Consume the stored attempt in the effect, never during rendering. Public
// errors and successful redirects both come from the same async operation.
async function completeOAuth(search: Pick<URLSearchParams, "get">) {
  const attempt = takeOAuthAttempt()
  const code = search.get("code")
  if (search.get("error")) {
    throw new Error("The sign-in was not completed. Please try again.")
  }
  if (!code) throw new Error("No authorization code received")
  if (!attempt) throw new Error("OAuth session expired. Please try again.")
  if (search.get("state") !== attempt.state) {
    throw new Error("Invalid state parameter. Please try again.")
  }

  const redirectUri = `${window.location.origin}/login/oauth/callback`
  await api.oauthCallback(attempt.provider, code, attempt.state, attempt.binding, redirectUri)
}

function OAuthCallbackContent() {
  const router = useRouter()
  const searchParams = useSearchParams()
  const [error, setError] = useState<string | null>(null)
  // The attempt is used once, even if React runs this effect again.
  const handled = useRef(false)

  useEffect(() => {
    if (handled.current) return
    handled.current = true

    completeOAuth(searchParams)
      .then(() => {
        router.push("/dashboard")
      })
      .catch((err) => {
        setError(err instanceof Error ? err.message : "Authentication failed")
      })
  }, [searchParams, router])

  if (error) {
    return (
      <div className="flex min-h-svh flex-col items-center justify-center p-6">
        <Card className="w-full max-w-sm">
          <CardContent className="flex flex-col items-center gap-4 p-8 text-center">
            <XCircle className="h-12 w-12 text-destructive" />
            <div>
              <h2 className="text-lg font-semibold">Authentication Failed</h2>
              <p className="text-sm text-muted-foreground mt-1">{error}</p>
            </div>
            <Button variant="outline" onClick={() => router.push("/login")} className="w-full">
              Back to Login
            </Button>
          </CardContent>
        </Card>
      </div>
    )
  }

  return (
    <div className="flex min-h-svh flex-col items-center justify-center p-6">
      <Card className="w-full max-w-sm">
        <CardContent className="flex flex-col items-center gap-4 p-8 text-center">
          <Loader2 className="h-10 w-10 animate-spin text-primary" />
          <div>
            <h2 className="text-lg font-semibold">Authenticating...</h2>
            <p className="text-sm text-muted-foreground mt-1">
              Completing sign-in with your provider
            </p>
          </div>
        </CardContent>
      </Card>
    </div>
  )
}
