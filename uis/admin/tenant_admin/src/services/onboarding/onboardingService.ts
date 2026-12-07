/**
 * Onboarding service — honest client-side validation only.
 * Server-side verification is performed by backend APIs.
 */

/**
 * v2.perm `tenants` entity roles — for bank/tenant-level staff.
 * These map directly to the relations defined in schemas/permify/v2.perm.
 */
export type TenantRole =
  | "super_admin"
  | "branch_manager"
  | "operations_manager"
  | "risk_manager"
  | "internal_auditor"
  | "it_admin"
  | "relationship_manager"
  | "trade_finance_admin"
  | "vault_manager"
  | "treasury_manager"
  | "loan_officer"
  | "compliance_officer"
  | "support_agent"
  | "teller"
  | "fraud_analyst";

export const TENANT_ROLE_LABELS: Record<TenantRole, string> = {
  super_admin: "Super Admin",
  branch_manager: "Branch Manager",
  operations_manager: "Operations Manager",
  risk_manager: "Risk Manager",
  internal_auditor: "Internal Auditor",
  it_admin: "IT Admin",
  relationship_manager: "Relationship Manager",
  trade_finance_admin: "Trade Finance Admin",
  vault_manager: "Vault Manager",
  treasury_manager: "Treasury Manager",
  loan_officer: "Loan Officer",
  compliance_officer: "Compliance Officer",
  support_agent: "Support Agent",
  teller: "Teller",
  fraud_analyst: "Fraud Analyst",
};

export const TENANT_ROLES = Object.keys(TENANT_ROLE_LABELS) as TenantRole[];

export interface OnboardingData {
  name: string;
  email: string;
  phone: string;
  address: string;
  city: string;
  state: string;
  country: string;
  postalCode?: string;
  bvn: string;
  nin: string;
  tenant_role: TenantRole;
}

export interface OnboardingResponse {
  success: boolean;
  message: string;
  data?: OnboardingData;
  errors?: ValidationError[];
}

export interface ValidationError {
  field: string;
  message: string;
}

export interface ValidationResponse {
  valid: boolean;
  error?: string;
  verified?: boolean;
}

class OnboardingService {
  private readonly ONBOARDING_COMPLETE_KEY = "admin_onboarding_complete";
  private readonly ONBOARDING_DATA_KEY = "admin_onboarding_data";

  isOnboardingComplete(): boolean {
    const completed = localStorage.getItem(this.ONBOARDING_COMPLETE_KEY);
    return completed === "true";
  }

  setOnboardingComplete(): void {
    localStorage.setItem(this.ONBOARDING_COMPLETE_KEY, "true");
  }

  getOnboardingData(): OnboardingData | null {
    const dataStr = localStorage.getItem(this.ONBOARDING_DATA_KEY);
    if (!dataStr) return null;
    try {
      return JSON.parse(dataStr);
    } catch {
      return null;
    }
  }

  setOnboardingData(data: OnboardingData): void {
    localStorage.setItem(this.ONBOARDING_DATA_KEY, JSON.stringify(data));
  }

  async submitOnboarding(data: OnboardingData): Promise<OnboardingResponse> {
    const validationErrors: ValidationError[] = [];

    const phoneValidation = this.validatePhoneNumber(data.phone);
    if (!phoneValidation.valid) {
      validationErrors.push({ field: "phone", message: phoneValidation.error || "Invalid phone number" });
    }

    const bvnValidation = this.validateBVN(data.bvn);
    if (!bvnValidation.valid) {
      validationErrors.push({ field: "bvn", message: bvnValidation.error || "Invalid BVN" });
    }

    const ninValidation = this.validateNIN(data.nin);
    if (!ninValidation.valid) {
      validationErrors.push({ field: "nin", message: ninValidation.error || "Invalid NIN" });
    }

    const emailValidation = this.validateEmail(data.email);
    if (!emailValidation.valid) {
      validationErrors.push({ field: "email", message: emailValidation.error || "Invalid email" });
    }

    if (validationErrors.length > 0) {
      return {
        success: false,
        message: "Validation failed. Please correct the errors and try again",
        errors: validationErrors,
      };
    }

    this.setOnboardingData(data);
    this.setOnboardingComplete();

    return {
      success: true,
      message: "Onboarding data submitted successfully",
      data,
    };
  }

  validatePhoneNumber(phone: string): { valid: boolean; error?: string } {
    const cleaned = phone.replace(/\D/g, "");
    if (cleaned.length === 11 && cleaned.startsWith("0")) {
      return { valid: true };
    }
    if (cleaned.length === 13 && cleaned.startsWith("234")) {
      return { valid: true };
    }
    if (cleaned.length === 10 && !cleaned.startsWith("0")) {
      return { valid: true };
    }
    return {
      valid: false,
      error: "Please enter a valid Nigerian phone number (e.g., 08012345678 or +2348012345678)",
    };
  }

  async validatePhoneNumberAsync(phone: string): Promise<ValidationResponse> {
    return this.validatePhoneNumber(phone);
  }

  validateBVN(bvn: string): { valid: boolean; error?: string } {
    const cleaned = bvn.replace(/\D/g, "");
    if (cleaned.length === 11) {
      return { valid: true };
    }
    return {
      valid: false,
      error: "BVN must be exactly 11 digits",
    };
  }

  async validateBVNAsync(bvn: string): Promise<ValidationResponse> {
    return this.validateBVN(bvn);
  }

  validateNIN(nin: string): { valid: boolean; error?: string } {
    const cleaned = nin.replace(/\D/g, "");
    if (cleaned.length === 11) {
      return { valid: true };
    }
    return {
      valid: false,
      error: "NIN must be exactly 11 digits",
    };
  }

  async validateNINAsync(nin: string): Promise<ValidationResponse> {
    return this.validateNIN(nin);
  }

  validateEmail(email: string): { valid: boolean; error?: string } {
    if (!email.trim()) {
      return { valid: false, error: "Email is required" };
    }
    const emailRegex = /^[^\s@]+@[^\s@]+\.[^\s@]+$/;
    if (!emailRegex.test(email)) {
      return { valid: false, error: "Please enter a valid email address" };
    }
    if (email.includes("..") || email.startsWith(".") || email.endsWith(".")) {
      return { valid: false, error: "Invalid email format" };
    }
    return { valid: true };
  }

  async validateEmailAsync(email: string): Promise<ValidationResponse> {
    return this.validateEmail(email);
  }

  resetOnboarding(): void {
    localStorage.removeItem(this.ONBOARDING_COMPLETE_KEY);
    localStorage.removeItem(this.ONBOARDING_DATA_KEY);
  }
}

export const onboardingService = new OnboardingService();
export default onboardingService;
