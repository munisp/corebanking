import httpStatus from "http-status";
import { tenantRepository } from "../../repositories/tenantRepository";
import { asyncHandler } from "../../middlewares/async";

export const deleteTenant = asyncHandler(async (req, res) => {
  const deleted = await tenantRepository.deleteTenant(req.params.tenant_id);

  if (!deleted) {
    return res.status(httpStatus.NOT_FOUND).json({
      message: "Tenant not found",
    });
  }

  return res.status(httpStatus.OK).json({
    message: "success",
    deleted: true,
  });
});
