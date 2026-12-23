-- 声明式 schema（MySQL）：迁移链在 HEAD 的期望结构。
-- 执行引擎仍是 golang-migrate；本文件用于漂移检查（make schema-drift）与迁移生成（make schema-gen）。
-- 维护流程与手写迁移口径见 backend/schema/README.md。
-- Create "users" table
CREATE TABLE `users` (
  `id` char(36) NOT NULL,
  `phone` varchar(20) NULL,
  `email` varchar(255) NULL,
  `password_hash` varchar(255) NULL COLLATE utf8mb4_bin,
  `nickname` varchar(100) NOT NULL DEFAULT "",
  `avatar` varchar(500) NOT NULL DEFAULT "",
  `role` varchar(20) NOT NULL DEFAULT "user" COLLATE utf8mb4_bin,
  `created_at` datetime(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
  `updated_at` datetime(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
  `status` varchar(20) NOT NULL DEFAULT "active" COLLATE utf8mb4_bin,
  PRIMARY KEY (`id`),
  UNIQUE INDEX `email` (`email`),
  INDEX `idx_users_created_at` (`created_at` DESC),
  INDEX `idx_users_cursor` (`created_at` DESC, `id` DESC),
  INDEX `idx_users_role_status` (`role`, `status`),
  UNIQUE INDEX `phone` (`phone`),
  CONSTRAINT `chk_users_role` CHECK (`role` in (_utf8mb4'admin',_utf8mb4'user')),
  CONSTRAINT `chk_users_status` CHECK (`status` in (_utf8mb4'active',_utf8mb4'disabled'))
) CHARSET utf8mb4 COLLATE utf8mb4_unicode_ci;
-- Create "admin_audit_logs" table
CREATE TABLE `admin_audit_logs` (
  `id` char(36) NOT NULL,
  `operator_id` char(36) NULL,
  `target_id` char(36) NULL,
  `action` varchar(64) NOT NULL,
  `before_value` json NULL,
  `after_value` json NULL,
  `created_at` datetime(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
  PRIMARY KEY (`id`),
  INDEX `idx_admin_audit_logs_created_at` (`created_at` DESC),
  INDEX `idx_admin_audit_logs_operator` (`operator_id`, `created_at` DESC),
  INDEX `idx_admin_audit_logs_target` (`target_id`, `created_at` DESC),
  CONSTRAINT `fk_admin_audit_operator` FOREIGN KEY (`operator_id`) REFERENCES `users` (`id`) ON UPDATE NO ACTION ON DELETE SET NULL,
  CONSTRAINT `fk_admin_audit_target` FOREIGN KEY (`target_id`) REFERENCES `users` (`id`) ON UPDATE NO ACTION ON DELETE SET NULL
) CHARSET utf8mb4 COLLATE utf8mb4_unicode_ci;
-- Create "todos" table
CREATE TABLE `todos` (
  `id` char(36) NOT NULL,
  `user_id` char(36) NOT NULL,
  `title` varchar(200) NOT NULL,
  `done` bool NOT NULL DEFAULT 0,
  `created_at` datetime(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
  `updated_at` datetime(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
  PRIMARY KEY (`id`),
  INDEX `idx_todos_cursor` (`user_id`, `created_at` DESC, `id` DESC),
  CONSTRAINT `fk_todos_user` FOREIGN KEY (`user_id`) REFERENCES `users` (`id`) ON UPDATE NO ACTION ON DELETE CASCADE
) CHARSET utf8mb4 COLLATE utf8mb4_unicode_ci;
-- Create "user_oauth" table
CREATE TABLE `user_oauth` (
  `id` char(36) NOT NULL,
  `user_id` char(36) NOT NULL,
  `provider` varchar(32) NOT NULL COLLATE utf8mb4_bin,
  `open_id` varchar(255) NOT NULL COLLATE utf8mb4_bin,
  `created_at` datetime(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
  PRIMARY KEY (`id`),
  INDEX `idx_user_oauth_user_id` (`user_id`),
  UNIQUE INDEX `uq_user_oauth_provider_open_id` (`provider`, `open_id`),
  CONSTRAINT `fk_user_oauth_user` FOREIGN KEY (`user_id`) REFERENCES `users` (`id`) ON UPDATE NO ACTION ON DELETE CASCADE
) CHARSET utf8mb4 COLLATE utf8mb4_unicode_ci;
-- Create "pending_session_revocations" table
CREATE TABLE `pending_session_revocations` (
  `user_id` char(36) NOT NULL,
  `request_id` char(36) NOT NULL,
  `version` bigint NOT NULL DEFAULT 1,
  `boundary_at` datetime(6) NOT NULL,
  `requested_at` datetime(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
  `attempts` int NOT NULL DEFAULT 0,
  `last_attempt_at` datetime(6) NULL,
  `next_attempt_at` datetime(6) NOT NULL,
  `last_error` text NULL,
  PRIMARY KEY (`user_id`),
  INDEX `idx_pending_session_revocations_next_attempt` (`next_attempt_at`),
  CONSTRAINT `fk_pending_revocations_user` FOREIGN KEY (`user_id`) REFERENCES `users` (`id`) ON UPDATE NO ACTION ON DELETE CASCADE
) CHARSET utf8mb4 COLLATE utf8mb4_unicode_ci;
