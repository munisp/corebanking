import { useEffect, useState } from "react";
import { TrendingUp, DollarSign, TrendingDown, BarChart3, Calendar } from "lucide-react";
import CrudWorkspace, { type CrudConfig } from "@/components/CrudWorkspace";
import apiClient from "@/services/api";

const config: CrudConfig = {
  domainKey: "treasury-liquidity",
  title: "Treasury & Liquidity",
  subtitle: "Cash forecasting, interbank placements, FX dealing, investment portfolio, ALM",
  icon: TrendingUp,
  accentColor: "bg-amber-600",
  idField: "id",
  statusField: "status",
  searchFields: ["id", "counterparty", "placement_type", "security_type"],
  apiBase: "/fx/v1/deals",
  fields: [
    { key: "security_type", label: "Security Type", type: "select", options: ["tbill", "bond", "commercial_paper"], required: true },
    { key: "issuer", label: "Issuer", type: "text", defaultValue: "FGN" },
    { key: "face_value", label: "Face Value (₦)", type: "number", required: true, min: 50000000 },
    { key: "purchase_price", label: "Purchase Price (₦)", type: "number", required: true },
    { key: "yield_rate", label: "Yield Rate (%)", type: "number", required: true },
    { key: "coupon_rate", label: "Coupon Rate (%)", type: "number" },
    { key: "maturity_date", label: "Maturity Date", type: "date", required: true },
    { key: "tenor_days", label: "Tenor (Days)", type: "number", defaultValue: 91 },
  ],
  columns: [
    { key: "id", label: "Investment ID" },
    { key: "security_type", label: "Type", render: (v) => String(v).toUpperCase() },
    { key: "face_value", label: "Face Value", render: (v) => `₦${Number(v).toLocaleString()}` },
    { key: "market_value", label: "Market Value", render: (v) => `₦${Number(v).toLocaleString()}` },
    { key: "yield_rate", label: "Yield", render: (v) => `${v}%` },
    { key: "maturity_date", label: "Maturity" },
    { key: "status", label: "Status" },
  ],
  actions: [
    { label: "Liquidate", key: "liquidate", condition: (r) => r.status === "active" },
  ],
};

export default function TreasuryWorkspace() {
  // W15-G4: wired treasury endpoints
  const [liquidityPosition, setLiquidityPosition] = useState<any>(null);
  const [fxRates, setFxRates] = useState<any[]>([]);
  const [maturingInvestments, setMaturingInvestments] = useState<any[]>([]);
  const [portfolioYield, setPortfolioYield] = useState<any>(null);
  const [almGap, setAlmGap] = useState<any[]>([]);

  useEffect(() => {
    apiClient.get("/treasury/api/v1/liquidity/position").then(r => setLiquidityPosition(r.data)).catch(() => {});
    apiClient.get("/treasury/api/v1/fx/rates").then(r => setFxRates(r.data?.items || [])).catch(() => {});
    apiClient.get("/treasury/api/v1/investments/maturing").then(r => setMaturingInvestments(r.data?.items || [])).catch(() => {});
    apiClient.get("/treasury/api/v1/investments/yield").then(r => setPortfolioYield(r.data)).catch(() => {});
    apiClient.get("/treasury/api/v1/alm/gap").then(r => setAlmGap(r.data?.items || [])).catch(() => {});
  }, []);

  return (
    <div className="space-y-6">
      {/* W15-G4: Treasury Summary Dashboard */}
      <div className="grid grid-cols-1 md:grid-cols-2 lg:grid-cols-5 gap-4">
        {liquidityPosition && (
          <div className="bg-card border border-border rounded-lg p-4 shadow-sm">
            <div className="flex items-center gap-2 mb-2">
              <DollarSign className="w-4 h-4 text-amber-600" />
              <p className="text-xs text-muted-foreground">Liquid Assets</p>
            </div>
            <p className="text-xl font-bold">₦{((liquidityPosition.totalLiquidAssets || 0) / 1e9).toFixed(2)}B</p>
            <p className="text-xs text-muted-foreground mt-1">Ratio: {(liquidityPosition.netLiquidityRatio || 0).toFixed(1)}%</p>
          </div>
        )}
        {portfolioYield && (
          <div className="bg-card border border-border rounded-lg p-4 shadow-sm">
            <div className="flex items-center gap-2 mb-2">
              <TrendingUp className="w-4 h-4 text-green-600" />
              <p className="text-xs text-muted-foreground">Portfolio Yield</p>
            </div>
            <p className="text-xl font-bold">{(portfolioYield.weightedYield || 0).toFixed(2)}%</p>
            <p className="text-xs text-muted-foreground mt-1">YTD: {(portfolioYield.ytdReturn || 0).toFixed(1)}%</p>
          </div>
        )}
        <div className="bg-card border border-border rounded-lg p-4 shadow-sm">
          <div className="flex items-center gap-2 mb-2">
            <TrendingDown className="w-4 h-4 text-blue-600" />
            <p className="text-xs text-muted-foreground">FX Rates</p>
          </div>
          <p className="text-xl font-bold">{fxRates.length}</p>
          <p className="text-xs text-muted-foreground mt-1">Active pairs</p>
        </div>
        <div className="bg-card border border-border rounded-lg p-4 shadow-sm">
          <div className="flex items-center gap-2 mb-2">
            <Calendar className="w-4 h-4 text-purple-600" />
            <p className="text-xs text-muted-foreground">Maturing Soon</p>
          </div>
          <p className="text-xl font-bold">{maturingInvestments.length}</p>
          <p className="text-xs text-muted-foreground mt-1">Investments</p>
        </div>
        <div className="bg-card border border-border rounded-lg p-4 shadow-sm">
          <div className="flex items-center gap-2 mb-2">
            <BarChart3 className="w-4 h-4 text-red-600" />
            <p className="text-xs text-muted-foreground">ALM Gaps</p>
          </div>
          <p className="text-xl font-bold">{almGap.length}</p>
          <p className="text-xs text-muted-foreground mt-1">Time buckets</p>
        </div>
      </div>

      <CrudWorkspace config={config} />
    </div>
  );
}
