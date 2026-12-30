// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import type { Metadata } from "next";
import { cookies } from "next/headers";
import { Toaster } from "sonner";
import { I18nProvider } from "@/components/i18n-provider";
import { LOCALE_COOKIE, resolveLocale } from "@/i18n/config";
import { messages } from "@/i18n/messages";
import "./globals.css";

// The language comes from the cookie the language menu writes, so the server
// renders each page in the language the browser will keep.
async function requestLocale() {
  return resolveLocale((await cookies()).get(LOCALE_COOKIE)?.value);
}

export async function generateMetadata(): Promise<Metadata> {
  const { title, description } = messages[await requestLocale()].metadata;
  return {
    title,
    description,
    icons: {
      icon: "/favicon.svg",
    },
  };
}

export default async function RootLayout({
  children,
}: Readonly<{
  children: React.ReactNode;
}>) {
  const locale = await requestLocale();
  return (
    <html lang={locale}>
      <body className="antialiased">
        <I18nProvider initialLocale={locale}>
          {children}
          <Toaster position="top-right" richColors />
        </I18nProvider>
      </body>
    </html>
  );
}
