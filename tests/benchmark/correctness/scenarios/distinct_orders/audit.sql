-- 正确性场景 distinct_orders 的只读数据库快照。
--
-- 该查询刻意读取三张表的全部行，而不是从正常订单向外 JOIN。只有全量快照
-- 才能发现“同总量漏一单并多一单”、额外渠道记录、额外结果处理记录或孤儿行。
-- 调用方必须把它指向一次性鲜库；运行时由编排器创建并拥有该库。
-- 凭据只通过 PG* 环境变量注入，不出现在本文件或参数中。

\set ON_ERROR_STOP on
\pset footer off
BEGIN TRANSACTION READ ONLY;
SET LOCAL statement_timeout = '60s';

SELECT json_build_object(
    'schema', 'payment-hub.correctness.audit-db.v1',
    'database', current_database(),
    'user', current_user,
    'payment_orders', COALESCE((
        SELECT json_agg(json_build_object(
            'id', id::text,
            'client_id', client_id,
            'business_order_no', business_order_no,
            'amount', amount,
            'currency', currency,
            'result', result,
            'mock_transaction_id', mock_transaction_id::text,
            'registered_at', registered_at,
            'confirmed_at', confirmed_at
        ) ORDER BY business_order_no)
        FROM payment_orders
    ), '[]'::json),
    'mock_transactions', COALESCE((
        SELECT json_agg(json_build_object(
            'id', id::text,
            'platform_reference_id', platform_reference_id::text,
            'amount', amount,
            'currency', currency,
            'result', result,
            'processed_at', processed_at
        ) ORDER BY id)
        FROM mock_transactions
    ), '[]'::json),
    'result_handling_records', COALESCE((
        SELECT json_agg(json_build_object(
            'id', id::text,
            'payment_order_id', payment_order_id::text,
            'request_id', request_id::text,
            'source', source,
            'observed_at', observed_at,
            'evidence', evidence,
            'result_before', result_before,
            'result_after', result_after,
            'decision', decision,
            'reason_code', reason_code,
            'reason_message', reason_message
        ) ORDER BY payment_order_id, observed_at, id)
        FROM result_handling_records
    ), '[]'::json)
);

COMMIT;
