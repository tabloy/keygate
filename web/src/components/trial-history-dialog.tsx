import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { RotateCcw, Search, X } from "lucide-react"
import { useState } from "react"
import { Link } from "react-router-dom"
import { showToast } from "@/components/toast"
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@/components/ui/alert-dialog"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import {
  DataTable,
  DataTableBody,
  DataTableCell,
  DataTableEmpty,
  DataTableHead,
  DataTableHeader,
  DataTablePagination,
  DataTableRow,
  useServerPagination,
} from "@/components/ui/data-table"
import { Dialog, DialogBody, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { useI18n } from "@/i18n"
import { admin, type Product, type TrialClaim } from "@/lib/api"
import { formatDate } from "@/lib/utils"

// The product's trial history (one trial per device): which devices used
// their trial, and a reset that lets one start a new trial. The ledger
// keeps hashes, so a device is found by the identifier its app sends.
export function TrialHistoryDialog({ product, onClose }: { product: Product; onClose: () => void }) {
  const { t } = useI18n()
  const qc = useQueryClient()
  const [input, setInput] = useState("")
  const [identifier, setIdentifier] = useState("")
  const [resetting, setResetting] = useState<TrialClaim | null>(null)
  const pg = useServerPagination(10, [identifier])

  const { data, isLoading } = useQuery({
    queryKey: ["admin", "trial-claims", product.id, identifier, pg.page, pg.pageSize],
    queryFn: () => admin.listTrialClaims(product.id, { identifier, ...pg.params }),
  })
  const { items: claims, total, totalPages } = pg.from(data, data?.claims)

  const resetMut = useMutation({
    mutationFn: (claim: TrialClaim) => admin.resetTrialClaim(product.id, claim.id),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["admin", "trial-claims", product.id] })
      showToast(t("trials.resetDone"), "success")
      setResetting(null)
    },
    onError: (e: Error) => showToast(e.message, "error"),
  })

  const search = (e: React.FormEvent) => {
    e.preventDefault()
    setIdentifier(input.trim())
  }
  const clear = () => {
    setInput("")
    setIdentifier("")
  }

  return (
    <Dialog open onOpenChange={onClose}>
      <DialogContent className="max-w-2xl h-[min(640px,85vh)]">
        <DialogHeader>
          <DialogTitle>
            {t("trials.title")} · {product.name}
          </DialogTitle>
          <DialogDescription>{t("trials.description")}</DialogDescription>
        </DialogHeader>
        {/* Above the scrolling body: the search stays in reach, and its
            focus ring is not cut off by the scroll box. */}
        <form onSubmit={search} className="flex shrink-0 gap-2">
          <div className="relative flex-1">
            <Search className="absolute left-3 top-1/2 -translate-y-1/2 h-4 w-4 text-muted-foreground" />
            <Input
              value={input}
              onChange={(e) => setInput(e.target.value)}
              placeholder={t("trials.searchPlaceholder")}
              aria-label={t("trials.searchPlaceholder")}
              className="pl-9 pr-9"
            />
            {input && (
              <button
                type="button"
                onClick={clear}
                title={t("trials.clearSearch")}
                aria-label={t("trials.clearSearch")}
                className="absolute right-2 top-1/2 -translate-y-1/2 rounded p-1 text-muted-foreground hover:text-foreground"
              >
                <X className="h-4 w-4" />
              </button>
            )}
          </div>
          <Button type="submit" variant="outline">
            {t("common.search")}
          </Button>
        </form>
        <DialogBody className="space-y-4">
          {isLoading ? (
            <div className="h-32 animate-pulse bg-muted rounded-lg" />
          ) : (
            <>
              <DataTable>
                <DataTableHeader>
                  <DataTableRow>
                    <DataTableHead>{t("trials.started")}</DataTableHead>
                    <DataTableHead>{t("trials.license")}</DataTableHead>
                    <DataTableHead>{t("common.status")}</DataTableHead>
                    <DataTableHead className="w-12" />
                  </DataTableRow>
                </DataTableHeader>
                <DataTableBody>
                  {claims.length === 0 && (
                    <DataTableEmpty colSpan={4} message={identifier ? t("trials.notFound") : t("trials.empty")} />
                  )}
                  {claims.map((c) => (
                    <DataTableRow key={c.id}>
                      <DataTableCell className="text-muted-foreground text-xs">
                        {formatDate(c.created_at)}
                      </DataTableCell>
                      <DataTableCell>
                        {c.license_id ? (
                          <Link
                            to={`/admin/licenses?id=${c.license_id}`}
                            className="font-mono text-xs hover:underline"
                            title={c.license_id}
                          >
                            {c.license_id.slice(0, 8)}
                          </Link>
                        ) : (
                          <span className="text-xs text-muted-foreground">{t("trials.licenseDeleted")}</span>
                        )}
                      </DataTableCell>
                      <DataTableCell>
                        {c.reset_at ? (
                          <Badge variant="outline" title={t("trials.resetOn", { date: formatDate(c.reset_at) })}>
                            {t("trials.resetBadge")}
                          </Badge>
                        ) : (
                          <Badge variant="secondary">{t("trials.used")}</Badge>
                        )}
                      </DataTableCell>
                      <DataTableCell className="w-12">
                        {c.reset_at ? (
                          <span className="block h-7 w-7" />
                        ) : (
                          <Button
                            variant="ghost"
                            size="icon"
                            className="h-7 w-7"
                            title={t("trials.reset")}
                            aria-label={t("trials.reset")}
                            onClick={() => setResetting(c)}
                          >
                            <RotateCcw className="h-3.5 w-3.5" />
                          </Button>
                        )}
                      </DataTableCell>
                    </DataTableRow>
                  ))}
                </DataTableBody>
              </DataTable>
              {total > 0 && (
                <DataTablePagination
                  page={pg.page}
                  totalPages={totalPages}
                  total={total}
                  pageSize={pg.pageSize}
                  onPageChange={pg.setPage}
                  onPageSizeChange={pg.setPageSize}
                />
              )}
            </>
          )}
        </DialogBody>
      </DialogContent>

      <AlertDialog open={!!resetting} onOpenChange={() => setResetting(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>{t("trials.resetTitle")}</AlertDialogTitle>
            <AlertDialogDescription>{t("trials.resetConfirm")}</AlertDialogDescription>
          </AlertDialogHeader>
          <div className="flex justify-end gap-2">
            <AlertDialogCancel>{t("common.cancel")}</AlertDialogCancel>
            <AlertDialogAction
              disabled={resetMut.isPending}
              onClick={(e) => {
                e.preventDefault()
                if (resetting) resetMut.mutate(resetting)
              }}
            >
              {t("trials.reset")}
            </AlertDialogAction>
          </div>
        </AlertDialogContent>
      </AlertDialog>
    </Dialog>
  )
}
