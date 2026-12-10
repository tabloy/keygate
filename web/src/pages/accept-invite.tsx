import { useMutation, useQuery } from "@tanstack/react-query"
import { CheckCircle2, Loader2, UserPlus, XCircle } from "lucide-react"
import { useState } from "react"
import { Link, useNavigate, useSearchParams } from "react-router-dom"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card"
import { useAuth } from "@/hooks/use-auth"
import { useSiteConfig } from "@/hooks/use-site-config"
import { useI18n } from "@/i18n"
import { errorCode, invites } from "@/lib/api"

// The invite link sits in a mailbox for days, where scanners and link
// previews open it, so opening the page changes nothing: it shows the
// invitation, and only the Accept button accepts it. Accepting does not
// sign anyone in (#234); the invitee then signs in with a code, as
// everyone does.
export default function AcceptInvitePage() {
  const { t } = useI18n()
  const { user, logout } = useAuth()
  const navigate = useNavigate()
  const [params] = useSearchParams()
  const token = params.get("token") || ""
  const [switching, setSwitching] = useState(false)

  const preview = useQuery({
    queryKey: ["invite-preview", token],
    queryFn: () => invites.preview(token),
    enabled: !!token,
    retry: false,
    staleTime: Number.POSITIVE_INFINITY,
    // Dropped as soon as the page is left: coming back (Back from the
    // login page) asks the server again rather than offer an invitation
    // already used.
    gcTime: 0,
  })
  // Backend collapses bad/expired/already-accepted into one error, so
  // the page tells apart only "no seat is free", whose invitation still
  // stands. It shows the failure itself; the global toast stays out.
  const accept = useMutation({
    mutationFn: () => invites.accept(token),
    meta: { ownErrors: true },
  })

  if (!token) {
    return <Failed title={t("acceptInvite.missingToken")} desc={t("acceptInvite.missingTokenDesc")} />
  }
  // Fetching happens on arrival and on Retry only (it never goes stale):
  // either way the page waits rather than show a stale state.
  if (preview.isPending || preview.isFetching) {
    return (
      <Shell>
        <Loader2 className="h-8 w-8 animate-spin text-muted-foreground" />
        <p className="text-muted-foreground">{t("acceptInvite.loading")}</p>
      </Shell>
    )
  }
  const failure = preview.error ?? accept.error
  if (failure) {
    const code = errorCode(failure)
    if (code === "SEAT_LIMIT") {
      return <Failed title={t("acceptInvite.noSeatTitle")} desc={t("acceptInvite.noSeatDesc")} />
    }
    if (code === "SEAT_INVITE_INVALID") {
      // Often the invitee's own earlier accept (a reload, a lost
      // answer): signing in is then the way on.
      return (
        <Failed title={t("acceptInvite.invalidTitle")} desc={t("acceptInvite.invalidDesc")}>
          <Button asChild>
            <Link to="/login">{t("acceptInvite.signIn")}</Link>
          </Button>
        </Failed>
      )
    }
    // Anything else (the server unreachable, say) may pass: try again.
    return (
      <Failed
        title={t(accept.error ? "acceptInvite.acceptFailed" : "acceptInvite.loadFailed")}
        desc={t("acceptInvite.tryAgainDesc")}
      >
        <Button
          onClick={() => {
            accept.reset()
            void preview.refetch()
          }}
        >
          {t("common.retry")}
        </Button>
      </Failed>
    )
  }

  const invite = preview.data
  const product = invite?.product_name

  if (accept.isSuccess) {
    const email = invite?.email ?? accept.data.email
    const signedInAsInvitee = user && user.email.toLowerCase() === email.toLowerCase()
    const signIn = `/login?email=${encodeURIComponent(email)}`
    return (
      <Shell>
        <CheckCircle2 className="h-12 w-12 text-green-500" />
        <h3 className="text-xl font-semibold">
          {product ? t("acceptInvite.acceptedTitle", { product }) : t("acceptInvite.acceptedTitleNoProduct")}
        </h3>
        {signedInAsInvitee ? (
          <>
            <p className="text-muted-foreground">{t("acceptInvite.acceptedDesc")}</p>
            <Button className="mt-4" asChild>
              <Link to="/portal">{t("acceptInvite.openPortal")}</Link>
            </Button>
          </>
        ) : user ? (
          // Signed in as someone else: the login page would send them
          // to their own portal, so sign them out first.
          <>
            <p className="text-muted-foreground">{t("acceptInvite.switchDesc", { email, current: user.email })}</p>
            <Button
              className="mt-4"
              disabled={switching}
              onClick={async () => {
                setSwitching(true)
                // A logout that failed leaves them signed in, and the
                // login page would send them on to their own portal.
                if (await logout()) navigate(signIn)
                else setSwitching(false)
              }}
            >
              {switching && <Loader2 className="mr-2 h-4 w-4 animate-spin" />}
              {t("acceptInvite.switchAccount")}
            </Button>
          </>
        ) : (
          <>
            <p className="text-muted-foreground">{t("acceptInvite.signInDesc", { email })}</p>
            <Button className="mt-4" asChild>
              <Link to={signIn}>{t("acceptInvite.signIn")}</Link>
            </Button>
          </>
        )}
      </Shell>
    )
  }

  return (
    <Shell>
      <UserPlus className="h-12 w-12 text-primary" />
      <h3 className="text-xl font-semibold">
        {product ? t("acceptInvite.inviteTitle", { product }) : t("acceptInvite.inviteTitleNoProduct")}
      </h3>
      {invite && <p className="text-muted-foreground">{t("acceptInvite.inviteFor", { email: invite.email })}</p>}
      <Button className="mt-4" disabled={accept.isPending} onClick={() => accept.mutate()}>
        {accept.isPending && <Loader2 className="mr-2 h-4 w-4 animate-spin" />}
        {t("acceptInvite.accept")}
      </Button>
    </Shell>
  )
}

function Failed({ title, desc, children }: { title: string; desc: string; children?: React.ReactNode }) {
  const { t } = useI18n()
  return (
    <Shell>
      <XCircle className="h-12 w-12 text-destructive" />
      <h3 className="text-xl font-semibold">{title}</h3>
      <p className="text-muted-foreground">{desc}</p>
      <div className="mt-4 flex gap-2">
        {children}
        <Button asChild variant="outline">
          <Link to="/">{t("acceptInvite.goHome")}</Link>
        </Button>
      </div>
    </Shell>
  )
}

// The same frame as the login and checkout pages: the site's logo and
// name above the card's content.
function Shell({ children }: { children: React.ReactNode }) {
  const { site_name, logo_url, attribution_text, attribution_url } = useSiteConfig()
  return (
    <div className="flex flex-col items-center justify-center min-h-screen bg-muted/30 p-4">
      <Card className="w-full max-w-md text-center">
        <CardHeader>
          <div className="flex justify-center mb-2">
            <img src={logo_url || "/logo.svg"} alt={site_name} className="h-12 w-12" />
          </div>
          <CardTitle className="text-2xl">{site_name}</CardTitle>
        </CardHeader>
        <CardContent>
          {/* Announced as it changes (loading, invitation, accepted). */}
          <div className="flex flex-col items-center gap-3 py-4" aria-live="polite">
            {children}
          </div>
        </CardContent>
      </Card>
      {/* Attribution required by AGPL v3 Section 7(b) — see NOTICE */}
      <a
        href={attribution_url}
        target="_blank"
        rel="noopener noreferrer"
        className="mt-4 text-[10px] text-muted-foreground/40 hover:text-muted-foreground transition-colors"
      >
        {attribution_text}
      </a>
    </div>
  )
}
