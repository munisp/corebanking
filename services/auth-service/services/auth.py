from schemas.v1 import (
    CreateAuth,
    Login,
    SetupPassword,
    ForgotPassword,
    ResetPassword,
    ChangePassword,
    UpdateUser,
    Context,
)
from repositories import AuthRepository, DeviceRepository
from utils import (
    ApiError,
    generate_api_key,
    hash_api_secret,
    create_logger,
    PermissionManager,
    UserRole,
    get_otp_service,
    get_pin_service,
)
from adapters import KeycloakAdapter
from definitions import CreateKeycloakUser
from sqlalchemy.orm import Session
from utils.errors import raise_http_exception_handler

logger = create_logger(__name__)


class AuthService:
    """Auth Service"""

    def __init__(self, db: Session):
        self._db = db
        self._auth_repository = AuthRepository(db)
        self._device_repository = DeviceRepository(db)

    def create_auth(self, payload: CreateAuth, context: Context):
        auth = self._auth_repository.get_auth_by_email(payload.email, context.tenant_id)

        if auth:
            raise_http_exception_handler(
                status_code=409,
                message="User already exists.",
                code="AUTH-AUTH-INT-4001",
            )

        api_key = generate_api_key(24)
        api_secret = generate_api_key(32) + "123#"  # Password requirements
        # Only the salted hash is persisted; the plaintext secret is attached
        # transiently so the route can return it exactly once at creation.
        api_secret_hash = hash_api_secret(api_secret)

        create_keycloak_user_payload = CreateKeycloakUser(
            email=payload.email, user_name=payload.email
        )

        logger.info(f"create_keycloak_user_payload: {create_keycloak_user_payload}")

        keycloak_adapter = KeycloakAdapter(realm=context.keycloak_realm)

        logger.info(
            f"Creating Keycloak user for {payload.email} in realm {context.keycloak_realm}"
        )
        try:
            keycloak_adapter.create_user(payload=create_keycloak_user_payload)
            logger.info(f"✓ Keycloak user creation completed for {payload.email}")
        except Exception as e:
            logger.error(
                f"✗ Failed to create Keycloak user for {payload.email}: {str(e)}"
            )
            raise

        logger.info(f"Retrieving Keycloak user details for {payload.email}")
        keycloak_user = keycloak_adapter.get_user(payload.email)

        if keycloak_user is None:
            logger.error(
                f"✗ Failed to retrieve Keycloak user {payload.email} after creation"
            )
            raise ApiError(
                message="Failed to create user.",
                status_code=500,
                code="AUTH-AUTH-INT-5001",
            )

        logger.info(
            f"✓ successfully retrieved keycloak user: {keycloak_user.id} for {payload.email}"
        )

        # Create service account
        create_keycloak_service_account_payload = CreateKeycloakUser(
            email=api_key + "_" + payload.email, user_name=api_key, password=api_secret
        )

        # Never log the service-account payload: it contains a credential.
        logger.info(f"Creating service account for {payload.email}")
        try:
            keycloak_adapter.create_user(
                payload=create_keycloak_service_account_payload
            )
            logger.info(
                f"✓ successfully created keycloak service account for {payload.email}"
            )
        except Exception as e:
            logger.error(
                f"✗ Failed to create service account for {payload.email}: {str(e)}"
            )
            raise

        logger.info(f"Creating auth database record for {payload.email}")
        auth = self._auth_repository.create_auth(
            email=payload.email,
            user_role=payload.user_role,
            tenant_id=context.tenant_id,
            keycloak_id=keycloak_user.id,
            api_key=api_key,
            api_secret=api_secret_hash,
        )

        self._db.commit()
        # Transient, never persisted: lets the route return the plaintext
        # secret exactly once at creation time.
        auth._plaintext_api_secret = api_secret
        logger.info(f"✓ Auth database record created for {payload.email}")

        # Assign Permify v2.perm roles based on the explicit role fields
        # platform_role → assigned on `platform` entity (54link platform-level admins)
        # tenant_role   → assigned on `tenants`  entity (bank/tenant-level staff)
        logger.info(f"Assigning Permify permissions for {payload.email}")
        self._assign_initial_permissions(
            keycloak_user_id=keycloak_user.id,
            user_role=payload.user_role,
            tenant_id=context.tenant_id,
            platform_role=payload.platform_role,
            tenant_role=payload.tenant_role,
        )
        logger.info(f"✓ Permify permissions assigned for {payload.email}")

        # ST-04: also assign Keycloak realm roles on the user. Previously
        # adapters/keycloak.py assign_role_to_user had zero callers, so
        # realm_access.roles was never populated and the Go fleet's
        # X-User-Role (derived from realm_access.roles) stayed empty.
        self._assign_keycloak_realm_roles(
            keycloak_adapter=keycloak_adapter,
            keycloak_user_id=keycloak_user.id,
            user_role=payload.user_role,
            platform_role=payload.platform_role,
            tenant_role=payload.tenant_role,
        )

        return auth

    def _assign_keycloak_realm_roles(
        self,
        keycloak_adapter: KeycloakAdapter,
        keycloak_user_id: str,
        user_role: UserRole,
        platform_role: str = None,
        tenant_role: str = None,
    ) -> None:
        """ST-04: populate Keycloak realm_access.roles from the roles assigned
        at profile creation (platform_role / tenant_role / auth-level user_role).

        Fail-soft: any realm-role assignment failure is logged, never raised —
        Permify remains the canonical authorization store and a missing realm
        role must not abort onboarding.
        """
        role_names = [r for r in (platform_role, tenant_role) if r]
        if user_role:
            role_names.append(user_role.value if hasattr(user_role, "value") else str(user_role))
        for role_name in dict.fromkeys(role_names):
            try:
                keycloak_adapter.assign_role_to_user(keycloak_user_id, role_name)
            except Exception as e:
                logger.warning(
                    f"Keycloak realm-role assignment failed (fail-soft): "
                    f"role={role_name} user={keycloak_user_id}: {e}"
                )

    def delete_auth(self, keycloak_id: str, tenant_id: str, keycloak_realm: str) -> bool:
        """Remove an auth profile (DB) and its Keycloak identities (admin API).

        R1A saga-compensation contract behind DELETE /auth/{keycloak_id}
        (service-token callers only). Best-effort: returns False when the
        profile is absent (route surfaces 404); a missing Keycloak user is
        tolerated; Keycloak admin-API failures are logged and do NOT block the
        DB delete, but the orphaned identity is called out in the log.
        """
        auth = self._auth_repository.get_auth_by_keycloak_id(keycloak_id, tenant_id)
        if auth is None:
            return False

        try:
            adapter = KeycloakAdapter(realm=keycloak_realm)
            adapter.delete_user(keycloak_id)
            # Best-effort: also remove the companion service-account user
            # (created as "<api_key>_<email>") so it is not orphaned.
            service_account = adapter.get_user(f"{auth.api_key}_{auth.email}")
            if service_account is not None:
                adapter.delete_user(service_account.id)
        except Exception as e:
            logger.error(
                f"Keycloak deletion failed for keycloak_id={keycloak_id} — "
                f"proceeding with DB delete; identity may be orphaned: {e}"
            )

        self._auth_repository.delete_auth_by_keycloak_id(keycloak_id, tenant_id)
        self._db.commit()
        logger.info(f"Auth profile deleted for keycloak_id={keycloak_id} tenant={tenant_id}")
        return True

    def login(self, payload: Login, context: Context, device_info: dict = None) -> dict:
        """Auth Service - Login."""

        auth = self._auth_repository.get_auth_by_email(payload.email, context.tenant_id)

        if not auth:
            raise_http_exception_handler(
                status_code=401,
                message="Invalid credentials.",
                code="AUTH-AUTH-INT-4002",
            )

        logger.info(f"auth profile: {auth}")

        keycloak = KeycloakAdapter(realm=context.keycloak_realm)

        try:
            token_response = keycloak.request_user_token(auth.email, payload.password)
        except ApiError as e:
            # Handle Keycloak authentication errors (invalid password, etc.)
            logger.error(f"Keycloak authentication failed: {e.message}")

            error_description = ""
            if isinstance(e.payload, dict):
                error_description = str(e.payload.get("error_description", "")).lower()

            if "account is not fully set up" in error_description:
                raise_http_exception_handler(
                    status_code=403,
                    message="Account setup is incomplete. Please complete required account actions (for example password update or email verification) and try again.",
                    code="AUTH-AUTH-SETUP-4004",
                )

            raise_http_exception_handler(
                status_code=401,
                message="Invalid credentials.",
                code="AUTH-AUTH-INT-4003",
            )

        # Never log token material.
        logger.info(f"get user token success for {payload.email}")

        return {**token_response, "keycloak_id": auth.keycloak_id}

    def setup_password(self, payload: SetupPassword, context: Context) -> None:
        """Auth Service - Setup password."""

        if payload.password != payload.confirm_password:
            raise ApiError(
                message="Passwords dont match.",
                status_code=400,
                code="AUTH-AUTH-INT-5001",
            )

        auth = self._auth_repository.get_auth_by_keycloak_id(
            payload.keycloak_id, context.tenant_id
        )

        if not auth:
            raise_http_exception_handler(
                status_code=400,
                message="Invalid user.",
                code="AUTH-AUTH-INT-4003",
            )

        keycloak = KeycloakAdapter(realm=context.keycloak_realm)

        keycloak.set_user_password(payload.keycloak_id, payload.password)

    def forgot_password(self, payload: ForgotPassword, context: Context) -> dict:
        """Auth Service - Forgot password."""

        auth = self._auth_repository.get_auth_by_email(payload.email, context.tenant_id)

        if not auth:
            raise_http_exception_handler(
                status_code=404,
                message="User not found.",
                code="AUTH-AUTH-USER-4041",
            )

        otp_service = get_otp_service()
        otp_data = otp_service.generate_otp(
            keycloak_id=auth.keycloak_id,
            tenant_id=context.tenant_id,
            email=auth.email,
        )

        return {
            "message": "Password reset OTP generated.",
            "keycloak_id": auth.keycloak_id,
            "otp_expires_at": otp_data["expires_at"],
        }

    def reset_password(self, payload: ResetPassword, context: Context) -> None:
        """Auth Service - Reset password with OTP verification."""

        if payload.new_password != payload.confirm_password:
            raise_http_exception_handler(
                status_code=400,
                message="Passwords do not match.",
                code="AUTH-AUTH-RESET-4005",
            )

        if len(payload.new_password) < 8:
            raise_http_exception_handler(
                status_code=400,
                message="New password must be at least 8 characters.",
                code="AUTH-AUTH-RESET-4006",
            )

        auth = self._auth_repository.get_auth_by_keycloak_id(
            payload.keycloak_id, context.tenant_id
        )

        if not auth:
            raise_http_exception_handler(
                status_code=400,
                message="Invalid user.",
                code="AUTH-AUTH-RESET-4007",
            )

        otp_service = get_otp_service()
        otp_result = otp_service.verify_otp(
            keycloak_id=payload.keycloak_id,
            tenant_id=context.tenant_id,
            otp_code=payload.otp_code,
        )

        if not otp_result.get("valid"):
            raise_http_exception_handler(
                status_code=401,
                message=otp_result.get("message", "Invalid OTP code."),
                code="AUTH-AUTH-RESET-4011",
            )

        keycloak = KeycloakAdapter(realm=context.keycloak_realm)
        keycloak.set_user_password(payload.keycloak_id, payload.new_password)

    def change_password(
        self, payload: ChangePassword, context: Context, keycloak_id: str
    ) -> None:
        """Auth Service - Change password for authenticated user."""

        if payload.new_password != payload.confirm_password:
            raise_http_exception_handler(
                status_code=400,
                message="Passwords do not match.",
                code="AUTH-AUTH-CHANGE-4008",
            )

        if len(payload.new_password) < 8:
            raise_http_exception_handler(
                status_code=400,
                message="New password must be at least 8 characters.",
                code="AUTH-AUTH-CHANGE-4009",
            )

        if payload.current_password == payload.new_password:
            raise_http_exception_handler(
                status_code=400,
                message="New password must be different from current password.",
                code="AUTH-AUTH-CHANGE-4010",
            )

        auth = self._auth_repository.get_auth_by_keycloak_id(keycloak_id, context.tenant_id)

        if not auth:
            raise_http_exception_handler(
                status_code=404,
                message="User not found.",
                code="AUTH-AUTH-USER-4042",
            )

        keycloak = KeycloakAdapter(realm=context.keycloak_realm)

        try:
            keycloak.request_user_token(auth.email, payload.current_password)
        except ApiError:
            raise_http_exception_handler(
                status_code=401,
                message="Current password is incorrect.",
                code="AUTH-AUTH-CHANGE-4012",
            )

        keycloak.set_user_password(auth.keycloak_id, payload.new_password)

    def get_auth_by_api_key(self, key: str, secret: str, context: Context):
        return self._auth_repository.get_auth_by_api_key(key, secret, context.tenant_id)

    # ────────────────────────────────────────────────────────────────────
    # W12-A4A: UI-called session endpoints created for the mobile/web2 auth
    # family (verify-otp, verify-email, resend-otp, resend-verification,
    # logout, me, create-pin, update user). All mirror the existing handler
    # patterns: tenant-scoped repository lookups, Redis OTP/PIN services,
    # Keycloak admin operations via the adapter.
    # ────────────────────────────────────────────────────────────────────

    def _resolve_auth_for_otp(self, keycloak_id: str, context: Context):
        """Resolve the auth profile behind an OTP flow or raise 404."""
        auth = self._auth_repository.get_auth_by_keycloak_id(keycloak_id, context.tenant_id)
        if not auth:
            raise_http_exception_handler(
                status_code=404,
                message="User not found.",
                code="AUTH-AUTH-OTP-4041",
            )
        return auth

    def verify_otp(self, keycloak_id: str, otp_code: str, context: Context) -> dict:
        """Verify a login OTP against the Redis OTP store (single-use,
        attempt-throttled, TTL-bound — see utils/otp_service.py)."""
        auth = self._resolve_auth_for_otp(keycloak_id, context)

        otp_service = get_otp_service()
        otp_result = otp_service.verify_otp(
            keycloak_id=auth.keycloak_id,
            tenant_id=context.tenant_id,
            otp_code=otp_code,
        )

        if not otp_result.get("valid"):
            raise_http_exception_handler(
                status_code=401,
                message=otp_result.get("message", "Invalid OTP code."),
                code="AUTH-AUTH-OTP-4011",
            )

        return {
            "valid": True,
            "keycloak_id": auth.keycloak_id,
            "email": auth.email,
        }

    def verify_email(self, keycloak_id: str, token: str, context: Context) -> dict:
        """Verify the emailed verification token (same Redis OTP machinery),
        then flip emailVerified on the Keycloak identity (best-effort)."""
        result = self.verify_otp(keycloak_id, token, context)

        try:
            keycloak = KeycloakAdapter(realm=context.keycloak_realm)
            keycloak.update_user_profile(result["keycloak_id"], email_verified=True)
        except Exception as e:
            # Fail-soft: the OTP verification already succeeded; a Keycloak
            # attribute sync issue must not fail the user's verification.
            logger.warning(
                f"emailVerified flag sync failed for {result['keycloak_id']}: {e}"
            )

        return result

    def resend_otp(self, keycloak_id: str, context: Context) -> dict:
        """Generate a fresh login OTP for an existing user (mirrors
        forgot_password's generate path)."""
        auth = self._resolve_auth_for_otp(keycloak_id, context)

        otp_service = get_otp_service()
        otp_data = otp_service.generate_otp(
            keycloak_id=auth.keycloak_id,
            tenant_id=context.tenant_id,
            email=auth.email,
        )

        return {
            "message": "OTP regenerated.",
            "keycloak_id": auth.keycloak_id,
            "otp_expires_at": otp_data["expires_at"],
        }

    def resend_verification(self, keycloak_id: str, context: Context) -> dict:
        """Resend the email-verification OTP for an existing user."""
        result = self.resend_otp(keycloak_id, context)
        result["message"] = "Verification email regenerated."
        return result

    def logout(self, keycloak_id: str, context: Context) -> None:
        """Server-side logout: revoke every Keycloak session for the user and
        drop any pending OTP state. Best-effort on the identity revocation —
        the client discards its tokens regardless."""
        otp_service = get_otp_service()
        try:
            otp_service.invalidate_otp(keycloak_id, context.tenant_id)
        except Exception as e:
            logger.warning(f"OTP invalidation on logout failed for {keycloak_id}: {e}")

        try:
            keycloak = KeycloakAdapter(realm=context.keycloak_realm)
            keycloak.logout_user(keycloak_id)
        except Exception as e:
            logger.warning(f"Keycloak session revocation on logout failed for {keycloak_id}: {e}")

    def get_me(self, keycloak_id: str, context: Context) -> dict:
        """Return the authenticated user's auth profile (PG-backed)."""
        auth = self._auth_repository.get_auth_by_keycloak_id(keycloak_id, context.tenant_id)
        if not auth:
            raise_http_exception_handler(
                status_code=404,
                message="User not found.",
                code="AUTH-AUTH-USER-4043",
            )

        profile = auth.to_dict()
        # Never expose credential material.
        profile.pop("api_secret", None)
        profile.pop("api_key", None)
        return profile

    def create_pin(
        self,
        keycloak_id: str,
        new_pin: str,
        current_pin: str,
        context: Context,
    ) -> dict:
        """Create/rotate the transaction PIN for an authenticated user
        (salted hash in Redis — see utils/pin_service.py)."""
        auth = self._resolve_auth_for_otp(keycloak_id, context)

        pin_service = get_pin_service()
        result = pin_service.create_pin(
            keycloak_id=auth.keycloak_id,
            tenant_id=context.tenant_id,
            new_pin=new_pin,
            current_pin=current_pin,
        )

        if not result.get("success"):
            raise_http_exception_handler(
                status_code=400,
                message=result.get("message", "Failed to create PIN."),
                code="AUTH-AUTH-PIN-4001",
            )

        return result

    def update_user(
        self,
        keycloak_id: str,
        payload: UpdateUser,
        context: Context,
    ) -> dict:
        """Update the authenticated user's profile.

        Auth-owned field (email) is persisted on the PG auth record; identity
        attributes (name, phone) are forwarded to the Keycloak user."""
        auth = self._auth_repository.get_auth_by_keycloak_id(keycloak_id, context.tenant_id)
        if not auth:
            raise_http_exception_handler(
                status_code=404,
                message="User not found.",
                code="AUTH-AUTH-USER-4044",
            )

        if payload.email and payload.email != auth.email:
            existing = self._auth_repository.get_auth_by_email(payload.email, context.tenant_id)
            if existing and existing.keycloak_id != auth.keycloak_id:
                raise_http_exception_handler(
                    status_code=409,
                    message="Email already in use.",
                    code="AUTH-AUTH-USER-4091",
                )
            auth.email = payload.email
            self._db.commit()

        keycloak = KeycloakAdapter(realm=context.keycloak_realm)
        keycloak.update_user_profile(
            auth.keycloak_id,
            first_name=payload.first_name,
            last_name=payload.last_name,
            email=payload.email,
            phone_number=payload.phone_number,
        )

        profile = auth.to_dict()
        profile.pop("api_secret", None)
        profile.pop("api_key", None)
        if payload.first_name is not None:
            profile["first_name"] = payload.first_name
        if payload.last_name is not None:
            profile["last_name"] = payload.last_name
        if payload.phone_number is not None:
            profile["phone_number"] = payload.phone_number
        return profile

    def _assign_initial_permissions(
        self,
        keycloak_user_id: str,
        user_role: UserRole,
        tenant_id: str,
        platform_role: str = None,
        tenant_role: str = None,
    ) -> None:
        """
        Assign v2.perm Permify roles on user creation.

        - platform_role → written to the `platform` entity (54link-level admins)
        - tenant_role   → written to the `tenants`  entity (bank/tenant staff)
        - If neither is given, fall back to a sensible default derived from
          user_role (UserRole.SUPERADMIN → platform:super_admin, etc.)

        UserRole (SUPERADMIN/ADMIN/USER/GUEST) remains solely for Keycloak
        authentication-level routing and is never written to Permify directly.
        """
        try:
            from utils import RoleMapper

            permission_manager = PermissionManager()

            # ─── explicit platform role ──────────────────────────────────
            if platform_role:
                if RoleMapper.validate_platform_role(platform_role):
                    success = permission_manager.assign_platform_role(
                        user_id=keycloak_user_id,
                        tenant_id=tenant_id,
                        role=platform_role,
                        platform_id=tenant_id,
                    )
                    label = RoleMapper.get_platform_role_label(platform_role)
                    if success:
                        logger.info(
                            f"✓ platform:{platform_role} ({label}) → {keycloak_user_id}"
                        )
                    else:
                        logger.warning(
                            f"✗ failed: platform:{platform_role} → {keycloak_user_id}"
                        )
                else:
                    logger.warning(
                        f"Invalid platform_role '{platform_role}' — skipped. "
                        f"Valid: {PermissionManager.VALID_PLATFORM_ROLES}"
                    )

            # ─── explicit tenant role ────────────────────────────────────
            if tenant_role:
                if RoleMapper.validate_tenant_role(tenant_role):
                    success = permission_manager.assign_tenant_role(
                        user_id=keycloak_user_id,
                        tenant_id=tenant_id,
                        role=tenant_role,
                        tenant_entity_id=tenant_id,
                    )
                    label = RoleMapper.get_tenant_role_label(tenant_role)
                    if success:
                        logger.info(
                            f"✓ tenants:{tenant_role} ({label}) → {keycloak_user_id}"
                        )
                    else:
                        logger.warning(
                            f"✗ failed: tenants:{tenant_role} → {keycloak_user_id}"
                        )
                else:
                    logger.warning(
                        f"Invalid tenant_role '{tenant_role}' — skipped. "
                        f"Valid: {PermissionManager.VALID_TENANT_ROLES}"
                    )

            # ─── fallback: derive both roles from UserRole when nothing explicit set ─
            if not platform_role and not tenant_role and user_role:
                default_platform, default_tenant = RoleMapper.get_default_roles_for_user_role(user_role)

                if default_platform:
                    success = permission_manager.assign_platform_role(
                        user_id=keycloak_user_id,
                        tenant_id=tenant_id,
                        role=default_platform,
                        platform_id=tenant_id,
                    )
                    if success:
                        logger.info(
                            f"✓ platform:{default_platform} (default for UserRole={user_role.value}) → {keycloak_user_id}"
                        )
                    else:
                        logger.warning(
                            f"✗ failed: platform:{default_platform} → {keycloak_user_id}"
                        )

                if default_tenant:
                    success = permission_manager.assign_tenant_role(
                        user_id=keycloak_user_id,
                        tenant_id=tenant_id,
                        role=default_tenant,
                        tenant_entity_id=tenant_id,
                    )
                    if success:
                        logger.info(
                            f"✓ tenants:{default_tenant} (default for UserRole={user_role.value}) → {keycloak_user_id}"
                        )
                    else:
                        logger.warning(
                            f"✗ failed: tenants:{default_tenant} → {keycloak_user_id}"
                        )

                if not default_platform and not default_tenant:
                    logger.info(
                        f"No automatic Permify role for user {keycloak_user_id} "
                        f"(UserRole={user_role}). Assign explicitly via /permissions API."
                    )

        except Exception as e:
            logger.error(f"Error assigning initial Permify permissions: {str(e)}")
            # Do not fail user creation if permission assignment fails

    def refresh_token(self, refresh_token: str, context: Context) -> dict:
        """Exchange a refresh token for a new access token via Keycloak."""
        try:
            keycloak = KeycloakAdapter(realm=context.keycloak_realm)
            result = keycloak.refresh_user_token(refresh_token)
            return {
                "access_token": result.get("access_token"),
                "refresh_token": result.get("refresh_token"),
                "expires_in": result.get("expires_in"),
                "token_type": result.get("token_type", "Bearer"),
            }
        except Exception as e:
            logger.error(f"refresh_token failed: {e}")
            raise_http_exception_handler(
                status_code=401,
                message="Invalid or expired refresh token.",
                code="AUTH-AUTH-REF-4011",
            )

    def verify_mfa(self, keycloak_id: str, code: str, context: Context) -> dict:
        """Verify MFA/OTP code for a user."""
        auth = self._resolve_auth_for_otp(keycloak_id, context)
        otp_service = get_otp_service()
        otp_result = otp_service.verify_otp(
            keycloak_id=auth.keycloak_id,
            tenant_id=context.tenant_id,
            otp_code=code,
        )
        if not otp_result.get("valid"):
            raise_http_exception_handler(
                status_code=401,
                message=otp_result.get("message", "Invalid MFA code."),
                code="AUTH-AUTH-MFA-4011",
            )
        return {
            "valid": True,
            "keycloak_id": auth.keycloak_id,
            "email": auth.email,
        }
