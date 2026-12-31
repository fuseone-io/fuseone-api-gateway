// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { act, cleanup, fireEvent, render, screen, waitFor } from "./intl"
import { afterEach, describe, expect, it, vi } from "vitest"
import { toast } from "sonner"
import RegisterPage from "@/app/(auth)/register/page"
import LoginPage from "@/app/(auth)/login/page"
import { ApiError } from "@/lib/api-client"
import AuthLayout from "@/app/(auth)/layout"
import DashboardLayout from "@/app/(dashboard)/layout"
import { PortalNav } from "@/components/portal-nav"
import { Footer } from "@/components/landing/footer"

const push = vi.fn()
vi.mock("next/navigation", () => ({
  useRouter: () => ({ push }),
  usePathname: () => "/dashboard",
  useSearchParams: () => new URLSearchParams(),
}))
const register = vi.fn()
const login = vi.fn()
const auth = {
  login,
  isAuthenticated: true,
  user: { id: "u1", username: "ana", email: "ana@example.com", full_name: "Ana Souza", role: "developer" },
  register,
  logout: vi.fn(),
  portalAccess: "granted",
  fetchProfile: vi.fn().mockResolvedValue(undefined),
}
vi.mock("@/stores/auth-store", () => ({ useAuthStore: () => auth }))
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }))

afterEach(() => {
  cleanup()
  vi.clearAllMocks()
})

function fill(fields: Record<string, string>) {
  for (const [label, value] of Object.entries(fields)) {
    fireEvent.change(screen.getByLabelText(label), { target: { value } })
  }
}

describe("registration", () => {
  it("asks for the password length the backend requires", async () => {
    render(<RegisterPage />)
    fill({ "Full Name *": "Ana Souza", "Email *": "ana@example.com", "Username *": "ana", "Password *": "1234567" })
    fireEvent.click(screen.getByRole("button", { name: /Create Account/ }))
    expect(toast.error).toHaveBeenCalledWith("Password must be at least 8 characters")
    expect(register).not.toHaveBeenCalled()

    fill({ "Password *": "12345678" })
    fireEvent.click(screen.getByRole("button", { name: /Create Account/ }))
    await waitFor(() =>
      expect(register).toHaveBeenCalledWith({
        full_name: "Ana Souza",
        email: "ana@example.com",
        username: "ana",
        password: "12345678",
      }),
    )
  })

  it("asks for the username length the backend requires", () => {
    render(<RegisterPage />)
    fill({ "Full Name *": "Ana Souza", "Email *": "ana@example.com", "Username *": "an", "Password *": "12345678" })
    fireEvent.click(screen.getByRole("button", { name: /Create Account/ }))
    expect(toast.error).toHaveBeenCalledWith("The username must have 3 to 50 characters")
    expect(register).not.toHaveBeenCalled()
  })

  it.each([
    ["a😀", "12345678", "The username must have 3 to 50 characters"],
    ["ana", "123456😀", "Password must be at least 8 characters"],
  ])("counts Unicode code points for %s as the backend does", async (username, password, message) => {
    render(<RegisterPage />)
    fill({ "Full Name *": "Ana", "Email *": "ana@example.com", "Username *": username, "Password *": password })
    await act(async () => { fireEvent.click(screen.getByRole("button", { name: /Create Account/ })) })
    expect(register).not.toHaveBeenCalled()
    expect(toast.error).toHaveBeenCalledWith(message)
  })

  it("does not offer a company field the backend does not keep", () => {
    render(<RegisterPage />)
    expect(screen.queryByLabelText(/Company/)).toBeNull()
  })

  it("speaks Portuguese when the portal is in Portuguese", () => {
    render(<RegisterPage />, { locale: "pt-BR" })
    expect(screen.getByRole("heading", { name: "Crie sua conta" })).toBeTruthy()
    fill({ "Nome completo *": "Ana", "E-mail *": "ana@example.com", "Usuário *": "ana", "Senha *": "123" })
    fireEvent.click(screen.getByRole("button", { name: /Criar conta/ }))
    expect(toast.error).toHaveBeenCalledWith("A senha precisa ter pelo menos 8 caracteres")
  })
})

function refuse(status: number, message: string) {
  return new ApiError(status, "", { error: { code: "X", message } })
}

describe("sign-in", () => {
  async function signIn(error: unknown, locale: "en" | "pt-BR" = "en") {
    login.mockRejectedValueOnce(error)
    render(<LoginPage />, { locale })
    fireEvent.change(screen.getByLabelText(locale === "en" ? "Username" : "Usuário"), { target: { value: "ana" } })
    fireEvent.change(screen.getByLabelText(locale === "en" ? "Password" : "Senha"), { target: { value: "secret123" } })
    fireEvent.click(screen.getByRole("button", { name: locale === "en" ? /Sign In/ : /Entrar/ }))
    await waitFor(() => expect(toast.error).toHaveBeenCalled())
    return vi.mocked(toast.error).mock.calls[0][0]
  }

  it("says the credentials are wrong in the portal's language", async () => {
    expect(await signIn(refuse(401, "invalid credentials"), "pt-BR")).toBe("Usuário ou senha inválidos")
  })

  it("says when the account is disabled", async () => {
    expect(await signIn(refuse(401, "account is disabled"))).toBe("This account is disabled. Contact the portal's administrator.")
  })

  it("never shows an internal error", async () => {
    expect(await signIn(refuse(401, "finding user: connection refused"))).toBe("Invalid credentials")
    vi.mocked(toast.error).mockClear()
    cleanup()
    expect(await signIn(refuse(500, "pq: relation does not exist"))).toBe("Failed to sign in. Please try again.")
  })
})

describe("registration refusals", () => {
  async function submit(error: unknown, locale: "en" | "pt-BR" = "en") {
    register.mockRejectedValueOnce(error)
    render(<RegisterPage />, { locale })
    const labels: Record<string, string> = locale === "en"
      ? { "Full Name *": "Ana", "Email *": "ana@example.com", "Username *": "ana", "Password *": "12345678" }
      : { "Nome completo *": "Ana", "E-mail *": "ana@example.com", "Usuário *": "ana", "Senha *": "12345678" }
    fill(labels)
    fireEvent.click(screen.getByRole("button", { name: locale === "en" ? /Create Account/ : /Criar conta/ }))
    await waitFor(() => expect(toast.error).toHaveBeenCalled())
    return vi.mocked(toast.error).mock.calls[0][0]
  }

  it("says a username or email is taken in the portal's language", async () => {
    expect(await submit(refuse(409, "username already taken"), "pt-BR")).toBe("Este usuário já está em uso")
    vi.mocked(toast.error).mockClear()
    cleanup()
    expect(await submit(refuse(409, "email already registered"))).toBe("This email is already registered")
  })

  it("never shows a validator's or server's message", async () => {
    const raw = "Key: 'DeveloperRegistration.Email' Error:Field validation for 'Email' failed on the 'email' tag"
    expect(await submit(refuse(400, raw))).toBe("Check the details you entered and try again.")
    vi.mocked(toast.error).mockClear()
    cleanup()
    expect(await submit(refuse(500, "failed to create account"))).toBe("Failed to create account. Please try again.")
  })
})

describe("language choice", () => {
  it("is offered on every layout", () => {
    for (const ui of [
      <PortalNav key="nav" />,
      <AuthLayout key="auth">form</AuthLayout>,
      <DashboardLayout key="dash">page</DashboardLayout>,
    ]) {
      render(ui)
      expect(screen.getAllByRole("button", { name: "Language" }).length).toBeGreaterThan(0)
      cleanup()
    }
  })

  it("translates the navigation and the footer", () => {
    render(
      <>
        <PortalNav />
        <Footer />
      </>,
      { locale: "pt-BR" },
    )
    expect(screen.getAllByRole("link", { name: "Catálogo de APIs" }).length).toBeGreaterThan(0)
    expect(screen.getByRole("button", { name: "Sair" })).toBeTruthy()
    expect(screen.getByText("Desenvolvido com o FuseOne API Gateway")).toBeTruthy()
  })
})
