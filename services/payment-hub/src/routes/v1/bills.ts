import express from "express";
import { v1 } from "../../controllers";

const router = express.Router();

router.route("/").get(v1.fetch_bills);

export default router;
