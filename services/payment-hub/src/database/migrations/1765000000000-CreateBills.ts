import { MigrationInterface, QueryRunner } from "typeorm";

export class CreateBills1765000000000 implements MigrationInterface {
    name = 'CreateBills1765000000000'

    public async up(queryRunner: QueryRunner): Promise<void> {
        await queryRunner.query(`CREATE SCHEMA IF NOT EXISTS "administration"`);
        await queryRunner.query(`
            CREATE TABLE IF NOT EXISTS "administration"."bills" (
                "id" uuid NOT NULL DEFAULT uuid_generate_v4(),
                "tenant_id" character varying NOT NULL DEFAULT '',
                "biller_code" character varying NOT NULL,
                "biller_name" character varying NOT NULL,
                "category" character varying NOT NULL DEFAULT 'utility',
                "customer_ref" character varying,
                "amount" numeric(18,2),
                "currency" character varying NOT NULL DEFAULT 'NGN',
                "status" character varying NOT NULL DEFAULT 'open',
                "created_at" TIMESTAMP NOT NULL DEFAULT now(),
                "updated_at" TIMESTAMP NOT NULL DEFAULT now(),
                "deleted_at" TIMESTAMP,
                CONSTRAINT "PK_bills" PRIMARY KEY ("id")
            )`);
        await queryRunner.query(`CREATE INDEX IF NOT EXISTS "IDX_bills_tenant" ON "administration"."bills" ("tenant_id")`);
        await queryRunner.query(`CREATE INDEX IF NOT EXISTS "IDX_bills_biller" ON "administration"."bills" ("biller_code")`);
    }

    public async down(queryRunner: QueryRunner): Promise<void> {
        await queryRunner.query(`DROP TABLE IF EXISTS "administration"."bills"`);
    }
}
