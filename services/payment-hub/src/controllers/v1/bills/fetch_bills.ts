import { asyncHandler } from "../../../middlewares/async";
import { AppDataSource } from "../../../database/dataSource";
import { getPagination } from "../../../utils/query";

interface BillRow {
  id: string;
  tenant_id: string;
  biller_code: string;
  biller_name: string;
  category: string;
  customer_ref: string | null;
  amount: string | null;
  currency: string;
  status: string;
  created_at: Date;
  updated_at: Date;
}

// fetch_bills lists bills/billers for the authenticated tenant.
// Fail-closed: a database error propagates to the error middleware (no fake data).
export const fetch_bills = asyncHandler<{ bills: BillRow[]; total: number }>(async (req, res) => {
  const tenantID =
    (req.headers["x-tenant-id"] as string) || (req.headers["x-tenant-name"] as string) || "";
  if (!tenantID) {
    return res.status(400).json({ error: "x-tenant-id header is required" });
  }

  const { skip, limit } = getPagination(req.query);
  const category = req.query.category as string | undefined;
  const status = (req.query.status as string) || "open";

  const params: unknown[] = [tenantID, status];
  let where = `WHERE tenant_id = $1 AND status = $2 AND deleted_at IS NULL`;
  if (category) {
    params.push(category);
    where += ` AND category = $${params.length}`;
  }

  const totalRows: { count: string }[] = await AppDataSource.query(
    `SELECT COUNT(*)::text AS count FROM "administration"."bills" ${where}`,
    params
  );

  let pageClause = "";
  if (limit > 0) {
    params.push(limit, skip);
    pageClause = ` LIMIT $${params.length - 1} OFFSET $${params.length}`;
  }

  const bills: BillRow[] = await AppDataSource.query(
    `SELECT id, tenant_id, biller_code, biller_name, category, customer_ref, amount, currency, status, created_at, updated_at
     FROM "administration"."bills" ${where} ORDER BY created_at DESC${pageClause}`,
    params
  );

  return res.json({ bills, total: Number(totalRows[0]?.count ?? 0) });
});
