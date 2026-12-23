-- 声明式 schema（PostgreSQL）：迁移链在 HEAD 的期望结构。
-- 执行引擎仍是 golang-migrate；本文件用于漂移检查（make schema-drift）与迁移生成（make schema-gen）。
-- 维护流程与手写迁移口径见 backend/schema/README.md。
-- Add new schema named "public"
CREATE SCHEMA IF NOT EXISTS "public";
-- Set comment to schema: "public"
COMMENT ON SCHEMA "public" IS 'standard public schema';
-- Create "users" table
CREATE TABLE "public"."users" (
  "id" uuid NOT NULL DEFAULT gen_random_uuid(),
  "phone" character varying(20) NULL,
  "email" character varying(255) NULL,
  "password_hash" character varying(255) NULL,
  "nickname" character varying(100) NOT NULL DEFAULT '',
  "avatar" character varying(500) NOT NULL DEFAULT '',
  "role" character varying(20) NOT NULL DEFAULT 'user',
  "created_at" timestamptz NOT NULL DEFAULT now(),
  "updated_at" timestamptz NOT NULL DEFAULT now(),
  "status" character varying(20) NOT NULL DEFAULT 'active',
  PRIMARY KEY ("id"),
  CONSTRAINT "users_email_key" UNIQUE ("email"),
  CONSTRAINT "users_phone_key" UNIQUE ("phone"),
  CONSTRAINT "users_role_check" CHECK ((role)::text = ANY ((ARRAY['admin'::character varying, 'user'::character varying])::text[])),
  CONSTRAINT "users_status_check" CHECK ((status)::text = ANY ((ARRAY['active'::character varying, 'disabled'::character varying])::text[]))
);
-- Create index "idx_users_created_at" to table: "users"
CREATE INDEX "idx_users_created_at" ON "public"."users" ("created_at" DESC);
-- Create index "idx_users_cursor" to table: "users"
CREATE INDEX "idx_users_cursor" ON "public"."users" ("created_at" DESC, "id" DESC);
-- Create index "idx_users_role_status" to table: "users"
CREATE INDEX "idx_users_role_status" ON "public"."users" ("role", "status");
-- Create index "users_email_lower_key" to table: "users"
CREATE UNIQUE INDEX "users_email_lower_key" ON "public"."users" ((lower((email)::text))) WHERE (email IS NOT NULL);
-- Create "admin_audit_logs" table
CREATE TABLE "public"."admin_audit_logs" (
  "id" uuid NOT NULL DEFAULT gen_random_uuid(),
  "operator_id" uuid NULL,
  "target_id" uuid NULL,
  "action" character varying(64) NOT NULL,
  "before_value" jsonb NULL,
  "after_value" jsonb NULL,
  "created_at" timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY ("id"),
  CONSTRAINT "admin_audit_logs_operator_id_fkey" FOREIGN KEY ("operator_id") REFERENCES "public"."users" ("id") ON UPDATE NO ACTION ON DELETE SET NULL,
  CONSTRAINT "admin_audit_logs_target_id_fkey" FOREIGN KEY ("target_id") REFERENCES "public"."users" ("id") ON UPDATE NO ACTION ON DELETE SET NULL
);
-- Create index "idx_admin_audit_logs_created_at" to table: "admin_audit_logs"
CREATE INDEX "idx_admin_audit_logs_created_at" ON "public"."admin_audit_logs" ("created_at" DESC);
-- Create index "idx_admin_audit_logs_operator" to table: "admin_audit_logs"
CREATE INDEX "idx_admin_audit_logs_operator" ON "public"."admin_audit_logs" ("operator_id", "created_at" DESC);
-- Create index "idx_admin_audit_logs_target" to table: "admin_audit_logs"
CREATE INDEX "idx_admin_audit_logs_target" ON "public"."admin_audit_logs" ("target_id", "created_at" DESC);
-- Create "todos" table
CREATE TABLE "public"."todos" (
  "id" uuid NOT NULL DEFAULT gen_random_uuid(),
  "user_id" uuid NOT NULL,
  "title" character varying(200) NOT NULL,
  "done" boolean NOT NULL DEFAULT false,
  "created_at" timestamptz NOT NULL DEFAULT now(),
  "updated_at" timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY ("id"),
  CONSTRAINT "todos_user_id_fkey" FOREIGN KEY ("user_id") REFERENCES "public"."users" ("id") ON UPDATE NO ACTION ON DELETE CASCADE
);
-- Create index "idx_todos_user_created_at" to table: "todos"
CREATE INDEX "idx_todos_user_created_at" ON "public"."todos" ("user_id", "created_at" DESC);
-- Create "user_oauth" table
CREATE TABLE "public"."user_oauth" (
  "id" uuid NOT NULL DEFAULT gen_random_uuid(),
  "user_id" uuid NOT NULL,
  "provider" character varying(32) NOT NULL,
  "open_id" character varying(255) NOT NULL,
  "created_at" timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY ("id"),
  CONSTRAINT "user_oauth_provider_open_id_key" UNIQUE ("provider", "open_id"),
  CONSTRAINT "user_oauth_user_id_fkey" FOREIGN KEY ("user_id") REFERENCES "public"."users" ("id") ON UPDATE NO ACTION ON DELETE CASCADE
);
-- Create index "idx_user_oauth_user_id" to table: "user_oauth"
CREATE INDEX "idx_user_oauth_user_id" ON "public"."user_oauth" ("user_id");
-- Create "pending_session_revocations" table
CREATE TABLE "public"."pending_session_revocations" (
  "user_id" uuid NOT NULL,
  "request_id" uuid NOT NULL,
  "version" bigint NOT NULL DEFAULT 1,
  "boundary_at" timestamptz NOT NULL,
  "requested_at" timestamptz NOT NULL DEFAULT now(),
  "attempts" integer NOT NULL DEFAULT 0,
  "last_attempt_at" timestamptz NULL,
  "next_attempt_at" timestamptz NOT NULL,
  "last_error" text NULL,
  PRIMARY KEY ("user_id"),
  CONSTRAINT "pending_session_revocations_user_id_fkey" FOREIGN KEY ("user_id") REFERENCES "public"."users" ("id") ON UPDATE NO ACTION ON DELETE CASCADE
);
-- Create index "idx_pending_session_revocations_next_attempt" to table: "pending_session_revocations"
CREATE INDEX "idx_pending_session_revocations_next_attempt" ON "public"."pending_session_revocations" ("next_attempt_at");
