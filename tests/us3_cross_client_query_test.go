//go:build integration

package tests

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"payment-hub/internal/payment"
	"payment-hub/tests/harness"
)

const (
	us3CrossClientScenario       = "cross_client_query"
	us3CrossClientEvidenceSchema = "payment-hub.us3.cross-client-query.v2"
)

// us3RunCrossClientSequentialQuery 使用同一真实应用二进制、两个独立接入方和三个
// 代际进程验证跨接入方查单隔离。A、B 共享同一个一次性隔离 PostgreSQL，但各有
// 独立客户端 ID、凭据和代际；三者复用同一个观察器/epoch，按 generation 分别
// 封口，最终一次性写入 harness 观察器证据。
//
// 第一阶段：A 建单后经两种 GET 路径读回；B 用自己的凭据顺序访问 A 的订单，只能
// 得到严格 404，且 B 的观察器没有 Pay/Query 调用，A/B 的订单、渠道和结果处理
// 事实保持不变。
// 第二阶段：A 保持活跃，B 用相同业务单号、不同金额建单；双方各按业务单号和
// 自己的支付 ID 读回自己的订单，并用对方支付 ID 得到严格 404。
// 第三阶段：双方各有一个仅本接入方可见的 UNKNOWN 订单和匹配 Mock 交易；对方
// 按支付 ID 和业务单号查询均得到严格 404，且被查方的订单、渠道和结果处理事实
// 不变、没有新增 QUERY 记录，证明未知订单路径也不会跨接入方读取或产生核实副作用。
//
// 本场景只复用 US3 的观测与 DB 读取设施，不写入既有固定 us3.json 场景枚举。
func us3RunCrossClientSequentialQuery(t *testing.T, repoRoot, runID, dsn, binary string) {
	t.Helper()
	pool := us1OpenPool(t)
	clientA := us1UniqueClientID(t)
	clientB := us1UniqueClientID(t)
	businessOrderNo := us1UniqueBusinessOrderNo(t)
	unknownBusinessA := us1UniqueBusinessOrderNo(t)
	unknownBusinessB := us1UniqueBusinessOrderNo(t)
	t.Cleanup(func() {
		us1CleanupBusiness(t, pool, clientA, businessOrderNo)
		us1CleanupBusiness(t, pool, clientA, unknownBusinessA)
		us1CleanupClient(t, pool, clientB)
	})

	artifacts, finishArtifacts := us3BeginCrossClientArtifacts(t, repoRoot, runID)
	recorder := &us3CrossClientRecorder{artifacts: artifacts}

	epoch := us1Epoch(t)
	socket := us1ObserverSocket(t)
	observer := us3StartObserver(t, runID, epoch, socket)
	if err := observer.Expect(1); err != nil {
		t.Fatal("US3 cross-client A observer expect failed")
	}
	processA, addrA := us3StartGeneration(t, artifacts, binary, repoRoot, dsn, clientA, us2APIKeyA, socket, runID, epoch, 1)

	response, body := us3CrossClientPost(t, "US3 cross-client A POST", addrA, us2APIKeyA, businessOrderNo, 100)
	envelope := us1ParseEnvelope(t, body)
	if envelope.Payment == nil {
		t.Fatal("US3 cross-client A POST response lacks payment")
	}
	paymentID := envelope.Payment.PaymentID
	created, createRequestID := us3RequirePaymentResponse(t, response, body, http.StatusCreated, paymentID, businessOrderNo, 100, "CNY", payment.ResultSucceeded)
	recorder.recordHTTP(t, "phase-1", "A create", "CREATE", 1, response, createRequestID, paymentID, string(created.Result))

	response, body = us3CrossClientGetID(t, "US3 cross-client A GET by id", addrA, us2APIKeyA, paymentID)
	byID, byIDRequestID := us3RequirePaymentResponse(t, response, body, http.StatusOK, paymentID, businessOrderNo, 100, "CNY", payment.ResultSucceeded)
	recorder.recordHTTP(t, "phase-1", "A GET by id", "BY_ID", 1, response, byIDRequestID, paymentID, string(byID.Result))
	us1RequireSamePayment(t, byID, created)

	response, body = us3CrossClientGetBusinessOrderNo(t, "US3 cross-client A GET by business order number", addrA, us2APIKeyA, businessOrderNo)
	byBusinessOrderNo, byBusinessOrderNoRequestID := us3RequirePaymentResponse(t, response, body, http.StatusOK, paymentID, businessOrderNo, 100, "CNY", payment.ResultSucceeded)
	recorder.recordHTTP(t, "phase-1", "A GET by business order number", "BY_BUSINESS_ORDER_NO", 1, response, byBusinessOrderNoRequestID, paymentID, string(byBusinessOrderNo.Result))
	us1RequireSamePayment(t, byBusinessOrderNo, created)

	if err := observer.Expect(2); err != nil {
		t.Fatal("US3 cross-client B observer expect failed")
	}
	processB, addrB := us3StartGeneration(t, artifacts, binary, repoRoot, dsn, clientB, us2APIKeyB, socket, runID, epoch, 2)

	orderBefore := us1ReadOrderState(t, pool, clientA, businessOrderNo)
	mockBefore := us1ReadMockState(t, pool, paymentID)
	recordsBefore := us3ReadRecords(t, pool, paymentID)
	ordersABefore, mocksABefore, tracesABefore := us1CountBusinessRows(t, pool, clientA)
	ordersBBefore, mocksBBefore, tracesBBefore := us1CountBusinessRows(t, pool, clientB)
	if ordersABefore != 1 || mocksABefore != 1 || tracesABefore != 1 {
		t.Fatalf("US3 cross-client A baseline counts mismatch: order=%d mock=%d trace=%d", ordersABefore, mocksABefore, tracesABefore)
	}
	if ordersBBefore != 0 || mocksBBefore != 0 || tracesBBefore != 0 {
		t.Fatalf("US3 cross-client B baseline counts mismatch: order=%d mock=%d trace=%d", ordersBBefore, mocksBBefore, tracesBBefore)
	}

	response, body = us3CrossClientGetID(t, "US3 cross-client B GET A payment by id", addrB, us2APIKeyB, paymentID)
	bByIDRequestID := us3RequireCrossClientNotFound(t, "US3 cross-client B GET A payment by id", response, body, paymentID, businessOrderNo)
	recorder.recordHTTP(t, "phase-1", "B GET A payment by id", "BY_ID", 2, response, bByIDRequestID, "", "")

	response, body = us3CrossClientGetBusinessOrderNo(t, "US3 cross-client B GET A business order number", addrB, us2APIKeyB, businessOrderNo)
	bByBusinessOrderNoRequestID := us3RequireCrossClientNotFound(t, "US3 cross-client B GET A business order number", response, body, paymentID, businessOrderNo)
	recorder.recordHTTP(t, "phase-1", "B GET A business order number", "BY_BUSINESS_ORDER_NO", 2, response, bByBusinessOrderNoRequestID, "", "")

	orderAfter := us1ReadOrderState(t, pool, clientA, businessOrderNo)
	mockAfter := us1ReadMockState(t, pool, paymentID)
	recordsAfter := us3ReadRecords(t, pool, paymentID)
	ordersAAfter, mocksAAfter, tracesAAfter := us1CountBusinessRows(t, pool, clientA)
	ordersBAfter, mocksBAfter, tracesBAfter := us1CountBusinessRows(t, pool, clientB)
	aFactsPhase1 := reflect.DeepEqual(orderBefore, orderAfter) &&
		reflect.DeepEqual(mockBefore, mockAfter) &&
		reflect.DeepEqual(recordsBefore, recordsAfter) &&
		ordersAAfter == ordersABefore && mocksAAfter == mocksABefore && tracesAAfter == tracesABefore
	if !aFactsPhase1 {
		t.Fatal("US3 cross-client B queries changed A order/mock/handling facts")
	}
	if ordersBAfter != ordersBBefore || mocksBAfter != mocksBBefore || tracesBAfter != tracesBBefore {
		t.Fatalf("US3 cross-client B counts changed across B queries: order=%d->%d mock=%d->%d trace=%d->%d",
			ordersBBefore, ordersBAfter, mocksBBefore, mocksBAfter, tracesBBefore, tracesBAfter)
	}

	// B 第一阶段结束即封口，0/0 的独立 generation 证明跨接入方 404 没有触发 Mock。
	us1StopProcess(t, processB)
	bObserverPhase1 := us3RequireCrossClientCalls(t, observer, 2, 0, 0)

	// 第二阶段保持 A 活跃，使用同一业务单号、不同金额由 B 建单。
	if err := observer.Expect(3); err != nil {
		t.Fatal("US3 cross-client B same-key observer expect failed")
	}
	processB3, addrB3 := us3StartGeneration(t, artifacts, binary, repoRoot, dsn, clientB, us2APIKeyB, socket, runID, epoch, 3)

	response, body = us3CrossClientPost(t, "US3 cross-client B same-business-key POST", addrB3, us2APIKeyB, businessOrderNo, 300)
	envelope = us1ParseEnvelope(t, body)
	if envelope.Payment == nil {
		t.Fatal("US3 cross-client B same-business-key POST response lacks payment")
	}
	bPaymentID := envelope.Payment.PaymentID
	if bPaymentID == paymentID {
		t.Fatal("US3 cross-client A and B reused the same payment id")
	}
	bCreated, bCreateRequestID := us3RequirePaymentResponse(t, response, body, http.StatusCreated, bPaymentID, businessOrderNo, 300, "CNY", payment.ResultSucceeded)
	recorder.recordHTTP(t, "phase-2", "B create same business order number", "CREATE", 3, response, bCreateRequestID, bPaymentID, string(bCreated.Result))

	bOrderCreated := us1ReadOrderState(t, pool, clientB, businessOrderNo)
	us1RequireOrderState(t, bOrderCreated, clientB, businessOrderNo, bPaymentID, 300, "CNY", payment.ResultSucceeded)
	bMockCreated := us1ReadMockState(t, pool, bPaymentID)
	us1RequireMockState(t, bMockCreated, bPaymentID, 300, "CNY", payment.ResultSucceeded)
	bHandlingCreated := us1ReadHandlingState(t, pool, bPaymentID)
	us1RequireHandlingState(t, bHandlingCreated, bPaymentID, bMockCreated.ID, 300, "CNY", payment.ResultSucceeded)
	bRecordsCreated := us3ReadRecords(t, pool, bPaymentID)
	if len(bRecordsCreated) != 1 || bRecordsCreated[0].Source != "PAYMENT" ||
		bRecordsCreated[0].Decision != "ACCEPT_CONFIRMATION" {
		t.Fatalf("US3 cross-client B creation handling records mismatch: %+v", bRecordsCreated)
	}
	ordersBCreated, mocksBCreated, tracesBCreated := us1CountBusinessRows(t, pool, clientB)
	if ordersBCreated != 1 || mocksBCreated != 1 || tracesBCreated != 1 {
		t.Fatalf("US3 cross-client B creation counts mismatch: order=%d mock=%d trace=%d",
			ordersBCreated, mocksBCreated, tracesBCreated)
	}

	response, body = us3CrossClientGetBusinessOrderNo(t, "US3 cross-client A same-business-key GET by business order number", addrA, us2APIKeyA, businessOrderNo)
	aByBusinessOrderNo, aByBusinessOrderNoRequestID := us3RequirePaymentResponse(t, response, body, http.StatusOK, paymentID, businessOrderNo, 100, "CNY", payment.ResultSucceeded)
	recorder.recordHTTP(t, "phase-2", "A GET own business order number", "BY_BUSINESS_ORDER_NO", 1, response, aByBusinessOrderNoRequestID, paymentID, string(aByBusinessOrderNo.Result))
	us1RequireSamePayment(t, aByBusinessOrderNo, created)

	response, body = us3CrossClientGetID(t, "US3 cross-client A own payment GET by id", addrA, us2APIKeyA, paymentID)
	aByID, aByIDRequestID := us3RequirePaymentResponse(t, response, body, http.StatusOK, paymentID, businessOrderNo, 100, "CNY", payment.ResultSucceeded)
	recorder.recordHTTP(t, "phase-2", "A GET own payment by id", "BY_ID", 1, response, aByIDRequestID, paymentID, string(aByID.Result))
	us1RequireSamePayment(t, aByID, created)

	response, body = us3CrossClientGetBusinessOrderNo(t, "US3 cross-client B same-business-key GET by business order number", addrB3, us2APIKeyB, businessOrderNo)
	bByBusinessOrderNoOwn, bByBusinessOrderNoOwnRequestID := us3RequirePaymentResponse(t, response, body, http.StatusOK, bPaymentID, businessOrderNo, 300, "CNY", payment.ResultSucceeded)
	recorder.recordHTTP(t, "phase-2", "B GET own business order number", "BY_BUSINESS_ORDER_NO", 3, response, bByBusinessOrderNoOwnRequestID, bPaymentID, string(bByBusinessOrderNoOwn.Result))
	us1RequireSamePayment(t, bByBusinessOrderNoOwn, bCreated)

	response, body = us3CrossClientGetID(t, "US3 cross-client B own payment GET by id", addrB3, us2APIKeyB, bPaymentID)
	bByID, bByIDRequestID := us3RequirePaymentResponse(t, response, body, http.StatusOK, bPaymentID, businessOrderNo, 300, "CNY", payment.ResultSucceeded)
	recorder.recordHTTP(t, "phase-2", "B GET own payment by id", "BY_ID", 3, response, bByIDRequestID, bPaymentID, string(bByID.Result))
	us1RequireSamePayment(t, bByID, bCreated)

	response, body = us3CrossClientGetID(t, "US3 cross-client A GET B payment by id", addrA, us2APIKeyA, bPaymentID)
	aCrossRequestID := us3RequireCrossClientNotFound(t, "US3 cross-client A GET B payment by id", response, body, bPaymentID, businessOrderNo)
	recorder.recordHTTP(t, "phase-2", "A GET B payment by id", "BY_ID", 1, response, aCrossRequestID, "", "")

	response, body = us3CrossClientGetID(t, "US3 cross-client B GET A payment by id", addrB3, us2APIKeyB, paymentID)
	bCrossRequestID := us3RequireCrossClientNotFound(t, "US3 cross-client B GET A payment by id", response, body, paymentID, businessOrderNo)
	recorder.recordHTTP(t, "phase-2", "B GET A payment by id", "BY_ID", 3, response, bCrossRequestID, "", "")

	aOrderFinal := us1ReadOrderState(t, pool, clientA, businessOrderNo)
	us1RequireOrderState(t, aOrderFinal, clientA, businessOrderNo, paymentID, 100, "CNY", payment.ResultSucceeded)
	aMockFinal := us1ReadMockState(t, pool, paymentID)
	aRecordsFinal := us3ReadRecords(t, pool, paymentID)
	ordersAFinal, mocksAFinal, tracesAFinal := us1CountBusinessRows(t, pool, clientA)
	aFactsPhase2 := reflect.DeepEqual(orderAfter, aOrderFinal) &&
		reflect.DeepEqual(mockAfter, aMockFinal) &&
		reflect.DeepEqual(recordsAfter, aRecordsFinal) &&
		ordersAFinal == ordersAAfter && mocksAFinal == mocksAAfter && tracesAFinal == tracesAAfter
	if !aFactsPhase2 {
		t.Fatalf("US3 cross-client phase 2 changed A facts: order=%d->%d mock=%d->%d trace=%d->%d",
			ordersAAfter, ordersAFinal, mocksAAfter, mocksAFinal, tracesAAfter, tracesAFinal)
	}

	bOrderFinal := us1ReadOrderState(t, pool, clientB, businessOrderNo)
	us1RequireOrderState(t, bOrderFinal, clientB, businessOrderNo, bPaymentID, 300, "CNY", payment.ResultSucceeded)
	bMockFinal := us1ReadMockState(t, pool, bPaymentID)
	bRecordsFinal := us3ReadRecords(t, pool, bPaymentID)
	ordersBFinal, mocksBFinal, tracesBFinal := us1CountBusinessRows(t, pool, clientB)
	bFactsPhase2 := reflect.DeepEqual(bOrderCreated, bOrderFinal) &&
		reflect.DeepEqual(bMockCreated, bMockFinal) &&
		reflect.DeepEqual(bRecordsCreated, bRecordsFinal) &&
		ordersBFinal == ordersBCreated && mocksBFinal == mocksBCreated && tracesBFinal == tracesBCreated
	if !bFactsPhase2 {
		t.Fatalf("US3 cross-client phase 2 queries changed B facts: order=%d->%d mock=%d->%d trace=%d->%d",
			ordersBCreated, ordersBFinal, mocksBCreated, mocksBFinal, tracesBCreated, tracesBFinal)
	}

	// 第三阶段：双方各有仅本接入方可见的 UNKNOWN 订单和匹配 Mock 交易。对方查询
	// 必须严格 404，且被查方订单仍为 UNKNOWN、没有新增 QUERY 处理记录或 Mock 核实。
	aUnknownMockID := payment.NewUUIDv4()
	aUnknownOrderID := us3SeedOrder(t, pool, clientA, unknownBusinessA, 700, payment.ResultUnknown, &aUnknownMockID, nil)
	us3SeedMock(t, pool, aUnknownMockID, aUnknownOrderID, 700, payment.ResultSucceeded, time.Now().UTC())
	bUnknownMockID := payment.NewUUIDv4()
	bUnknownOrderID := us3SeedOrder(t, pool, clientB, unknownBusinessB, 800, payment.ResultUnknown, &bUnknownMockID, nil)
	us3SeedMock(t, pool, bUnknownMockID, bUnknownOrderID, 800, payment.ResultSucceeded, time.Now().UTC())

	aUnknownBefore := us1ReadOrderState(t, pool, clientA, unknownBusinessA)
	us1RequireOrderState(t, aUnknownBefore, clientA, unknownBusinessA, aUnknownOrderID, 700, "CNY", payment.ResultUnknown)
	aUnknownMockBefore := us1ReadMockState(t, pool, aUnknownOrderID)
	us1RequireMockState(t, aUnknownMockBefore, aUnknownOrderID, 700, "CNY", payment.ResultSucceeded)
	if records := us3ReadRecords(t, pool, aUnknownOrderID); len(records) != 0 {
		t.Fatalf("US3 cross-client A unknown order unexpectedly has handling records: %+v", records)
	}
	bUnknownBefore := us1ReadOrderState(t, pool, clientB, unknownBusinessB)
	us1RequireOrderState(t, bUnknownBefore, clientB, unknownBusinessB, bUnknownOrderID, 800, "CNY", payment.ResultUnknown)
	bUnknownMockBefore := us1ReadMockState(t, pool, bUnknownOrderID)
	us1RequireMockState(t, bUnknownMockBefore, bUnknownOrderID, 800, "CNY", payment.ResultSucceeded)
	if records := us3ReadRecords(t, pool, bUnknownOrderID); len(records) != 0 {
		t.Fatalf("US3 cross-client B unknown order unexpectedly has handling records: %+v", records)
	}
	ordersAUnknownBefore, mocksAUnknownBefore, tracesAUnknownBefore := us1CountBusinessRows(t, pool, clientA)
	ordersBUnknownBefore, mocksBUnknownBefore, tracesBUnknownBefore := us1CountBusinessRows(t, pool, clientB)

	response, body = us3CrossClientGetID(t, "US3 cross-client B GET A unknown payment by id", addrB3, us2APIKeyB, aUnknownOrderID)
	bUnknownCrossIDRequestID := us3RequireCrossClientNotFound(t, "US3 cross-client B GET A unknown payment by id", response, body, aUnknownOrderID, unknownBusinessA)
	recorder.recordHTTP(t, "phase-3", "B GET A unknown payment by id", "BY_ID", 3, response, bUnknownCrossIDRequestID, "", "")

	response, body = us3CrossClientGetBusinessOrderNo(t, "US3 cross-client B GET A unknown business order number", addrB3, us2APIKeyB, unknownBusinessA)
	bUnknownCrossKeyRequestID := us3RequireCrossClientNotFound(t, "US3 cross-client B GET A unknown business order number", response, body, aUnknownOrderID, unknownBusinessA)
	recorder.recordHTTP(t, "phase-3", "B GET A unknown business order number", "BY_BUSINESS_ORDER_NO", 3, response, bUnknownCrossKeyRequestID, "", "")

	response, body = us3CrossClientGetID(t, "US3 cross-client A GET B unknown payment by id", addrA, us2APIKeyA, bUnknownOrderID)
	aUnknownCrossIDRequestID := us3RequireCrossClientNotFound(t, "US3 cross-client A GET B unknown payment by id", response, body, bUnknownOrderID, unknownBusinessB)
	recorder.recordHTTP(t, "phase-3", "A GET B unknown payment by id", "BY_ID", 1, response, aUnknownCrossIDRequestID, "", "")

	response, body = us3CrossClientGetBusinessOrderNo(t, "US3 cross-client A GET B unknown business order number", addrA, us2APIKeyA, unknownBusinessB)
	aUnknownCrossKeyRequestID := us3RequireCrossClientNotFound(t, "US3 cross-client A GET B unknown business order number", response, body, bUnknownOrderID, unknownBusinessB)
	recorder.recordHTTP(t, "phase-3", "A GET B unknown business order number", "BY_BUSINESS_ORDER_NO", 1, response, aUnknownCrossKeyRequestID, "", "")

	aUnknownAfter := us1ReadOrderState(t, pool, clientA, unknownBusinessA)
	aUnknownMockAfter := us1ReadMockState(t, pool, aUnknownOrderID)
	bUnknownAfter := us1ReadOrderState(t, pool, clientB, unknownBusinessB)
	bUnknownMockAfter := us1ReadMockState(t, pool, bUnknownOrderID)
	ordersAUnknownAfter, mocksAUnknownAfter, tracesAUnknownAfter := us1CountBusinessRows(t, pool, clientA)
	ordersBUnknownAfter, mocksBUnknownAfter, tracesBUnknownAfter := us1CountBusinessRows(t, pool, clientB)
	aUnknownRecords := us3ReadRecords(t, pool, aUnknownOrderID)
	bUnknownRecords := us3ReadRecords(t, pool, bUnknownOrderID)
	aUnknownFactsUnchanged := reflect.DeepEqual(aUnknownBefore, aUnknownAfter) &&
		reflect.DeepEqual(aUnknownMockBefore, aUnknownMockAfter) &&
		len(aUnknownRecords) == 0 &&
		ordersAUnknownAfter == ordersAUnknownBefore && mocksAUnknownAfter == mocksAUnknownBefore &&
		tracesAUnknownAfter == tracesAUnknownBefore
	bUnknownFactsUnchanged := reflect.DeepEqual(bUnknownBefore, bUnknownAfter) &&
		reflect.DeepEqual(bUnknownMockBefore, bUnknownMockAfter) &&
		len(bUnknownRecords) == 0 &&
		ordersBUnknownAfter == ordersBUnknownBefore && mocksBUnknownAfter == mocksBUnknownBefore &&
		tracesBUnknownAfter == tracesBUnknownBefore
	if !aUnknownFactsUnchanged {
		t.Fatalf("US3 cross-client A unknown order changed after cross-client queries: %+v", aUnknownAfter)
	}
	if !bUnknownFactsUnchanged {
		t.Fatalf("US3 cross-client B unknown order changed after cross-client queries: %+v", bUnknownAfter)
	}

	us1StopProcess(t, processB3)
	bObserverPhase23 := us3RequireCrossClientCalls(t, observer, 3, 1, 0)

	us1StopProcess(t, processA)
	aObserverPhase1 := us3RequireCrossClientCalls(t, observer, 1, 1, 0)

	uniqueRequestIDs := recorder.requireUniqueRequestIDs(t)
	if err := artifacts.RecordObserver(observer); err != nil {
		t.Fatal("US3 cross-client observer artifact record failed")
	}

	us3WriteScenarioEvidence(t, runID, us3CrossClientScenario, "phase-1-read-isolation", us3CrossClientReadIsolationEvidence{
		us3CrossClientEvidenceBase: us3CrossClientEvidenceBase{
			Schema:           us3CrossClientEvidenceSchema,
			Phase:            "B_CROSS_CLIENT_QUERIES",
			ACounts:          us3CrossClientRows{Orders: ordersAAfter, Mocks: mocksAAfter, Handling: tracesAAfter},
			BCounts:          us3CrossClientRows{Orders: ordersBAfter, Mocks: mocksBAfter, Handling: tracesBAfter},
			UniqueRequestIDs: uniqueRequestIDs,
			HTTP:             recorder.factsForPhase("phase-1"),
		},
		AGeneration:          1,
		BGeneration:          2,
		AObserver:            aObserverPhase1,
		BObserver:            bObserverPhase1,
		AOrderFactsUnchanged: aFactsPhase1,
		BNotFoundQueries:     recorder.countStatus("phase-1", http.StatusNotFound),
	})

	us3WriteScenarioEvidence(t, runID, us3CrossClientScenario, "phase-2-same-business-key", us3CrossClientSameBusinessKeyEvidence{
		us3CrossClientEvidenceBase: us3CrossClientEvidenceBase{
			Schema:           us3CrossClientEvidenceSchema,
			Phase:            "SAME_BUSINESS_KEY_INDEPENDENT_ORDERS",
			ACounts:          us3CrossClientRows{Orders: ordersAFinal, Mocks: mocksAFinal, Handling: tracesAFinal},
			BCounts:          us3CrossClientRows{Orders: ordersBFinal, Mocks: mocksBFinal, Handling: tracesBFinal},
			UniqueRequestIDs: uniqueRequestIDs,
			HTTP:             recorder.factsForPhase("phase-2"),
		},
		SameBusinessOrderNo:   bOrderFinal.BusinessOrderNo == aOrderFinal.BusinessOrderNo,
		BusinessOrderNoSHA256: us3RefSHA256(businessOrderNo),
		APaymentID:            paymentID,
		BPaymentID:            bPaymentID,
		PaymentIDsDistinct:    bPaymentID != paymentID,
		AAmount:               100,
		BAmount:               300,
		AGeneration:           1,
		BGeneration:           3,
		AObserver:             aObserverPhase1,
		BObserver:             bObserverPhase23,
		AFactsUnchanged:       aFactsPhase2,
		BFactsUnchanged:       bFactsPhase2,
		SelfQueries:           recorder.countStatus("phase-2", http.StatusOK),
		CrossClientNotFound:   recorder.countStatus("phase-2", http.StatusNotFound),
	})

	us3WriteScenarioEvidence(t, runID, us3CrossClientScenario, "phase-3-unknown-isolation", us3CrossClientUnknownIsolationEvidence{
		us3CrossClientEvidenceBase: us3CrossClientEvidenceBase{
			Schema:           us3CrossClientEvidenceSchema,
			Phase:            "UNKNOWN_ORDER_NO_CROSS_CLIENT_SIDE_EFFECTS",
			ACounts:          us3CrossClientRows{Orders: ordersAUnknownAfter, Mocks: mocksAUnknownAfter, Handling: tracesAUnknownAfter},
			BCounts:          us3CrossClientRows{Orders: ordersBUnknownAfter, Mocks: mocksBUnknownAfter, Handling: tracesBUnknownAfter},
			UniqueRequestIDs: uniqueRequestIDs,
			HTTP:             recorder.factsForPhase("phase-3"),
		},
		AUnknownPaymentID:      aUnknownOrderID,
		BUnknownPaymentID:      bUnknownOrderID,
		AUnknownBusinessSHA256: us3RefSHA256(unknownBusinessA),
		BUnknownBusinessSHA256: us3RefSHA256(unknownBusinessB),
		AGeneration:            1,
		BGeneration:            3,
		AObserver:              aObserverPhase1,
		BObserver:              bObserverPhase23,
		AFactsUnchanged:        aUnknownFactsUnchanged,
		BFactsUnchanged:        bUnknownFactsUnchanged,
		UnknownHandlingRecords: len(aUnknownRecords) + len(bUnknownRecords),
		CrossClientNotFound:    recorder.countStatus("phase-3", http.StatusNotFound),
		CrossClientSelfQueries: recorder.countStatus("phase-3", http.StatusOK),
	})

	us1CloseObserver(t, observer)
	finishArtifacts()
}

func us3BeginCrossClientArtifacts(t *testing.T, repoRoot, runID string) (*harness.Artifacts, func()) {
	t.Helper()
	collector := us3ReportInit(t, runID)
	scenarioRoot := filepath.Join(collector.root, runID, "scenarios", "us3", us3CrossClientScenario)
	if err := os.MkdirAll(scenarioRoot, 0o700); err != nil {
		t.Fatal("US3 cross-client artifact root creation failed")
	}
	if err := us1ValidateArtifactRoot(scenarioRoot); err != nil {
		t.Fatal("US3 cross-client artifact root is unsafe")
	}
	artifacts, err := harness.BeginArtifacts(harness.ArtifactConfig{
		Root:       scenarioRoot,
		SourceRoot: repoRoot,
		RunID:      runID,
	})
	if err != nil {
		t.Fatal("US3 cross-client artifacts begin failed")
	}
	finished := false
	finish := func() {
		if finished {
			return
		}
		finished = true
		if _, err := artifacts.Finish(); err != nil {
			t.Fatal("US3 cross-client artifacts finish failed")
		}
	}
	t.Cleanup(func() {
		if finished {
			return
		}
		if _, err := artifacts.Finish(); err != nil {
			t.Errorf("US3 cross-client artifacts cleanup finish failed")
		}
	})
	return artifacts, finish
}

func us3CrossClientPost(t *testing.T, label, addr, apiKey, businessOrderNo string, amount int64) (*http.Response, []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	response, body, err := us1PostPayment(ctx, addr, apiKey, businessOrderNo, amount, "CNY")
	if err != nil {
		t.Fatalf("%s failed", label)
	}
	return response, body
}

func us3CrossClientGetID(t *testing.T, label, addr, apiKey, paymentID string) (*http.Response, []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	response, body, err := us1GetByID(ctx, addr, apiKey, paymentID)
	if err != nil {
		t.Fatalf("%s failed", label)
	}
	return response, body
}

func us3CrossClientGetBusinessOrderNo(t *testing.T, label, addr, apiKey, businessOrderNo string) (*http.Response, []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	response, body, err := us1GetByBusinessOrderNo(ctx, addr, apiKey, businessOrderNo)
	if err != nil {
		t.Fatalf("%s failed", label)
	}
	return response, body
}

func us3RequireCrossClientNotFound(t *testing.T, label string, response *http.Response, body []byte, paymentID, businessOrderNo string) string {
	t.Helper()
	requestID := us1RequireErrorResponse(t, response, body, http.StatusNotFound, "PAYMENT_NOT_FOUND")
	if location := response.Header.Get("Location"); location != "" {
		t.Fatalf("%s: cross-client 404 must not carry Location", label)
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatalf("%s: error body is not a JSON object", label)
	}
	if len(raw) != 2 {
		t.Fatalf("%s: error body must contain exactly request_id and error", label)
	}
	if _, ok := raw["request_id"]; !ok {
		t.Fatalf("%s: error body lacks request_id", label)
	}
	errorRaw, ok := raw["error"]
	if !ok {
		t.Fatalf("%s: error body lacks error", label)
	}
	var rawError map[string]json.RawMessage
	if err := json.Unmarshal(errorRaw, &rawError); err != nil || len(rawError) != 2 {
		t.Fatalf("%s: error object must contain exactly code and message", label)
	}
	if _, ok := rawError["code"]; !ok {
		t.Fatalf("%s: error object lacks code", label)
	}
	if _, ok := rawError["message"]; !ok {
		t.Fatalf("%s: error object lacks message", label)
	}

	envelope := us1ParseEnvelope(t, body)
	if envelope.Payment != nil || envelope.Error == nil || len(envelope.Issues) != 0 {
		t.Fatalf("%s: error response carried a payment or issue field", label)
	}
	lowerBody := strings.ToLower(string(body))
	if strings.Contains(lowerBody, strings.ToLower(paymentID)) {
		t.Fatalf("%s: error response leaked the payment id", label)
	}
	if strings.Contains(lowerBody, strings.ToLower(businessOrderNo)) {
		t.Fatalf("%s: error response leaked the business order number", label)
	}
	return requestID
}

type us3CrossClientObserverEvidence struct {
	Generation        uint64 `json:"generation"`
	Trusted           bool   `json:"trusted"`
	PaymentCalls      uint64 `json:"payment_calls"`
	QueryCalls        uint64 `json:"query_calls"`
	QueryApplications int    `json:"query_applications"`
	QueryApplyCount   int    `json:"query_apply_count"`
	ReceiptLastSeq    uint64 `json:"receipt_last_seq"`
}

type us3CrossClientRows struct {
	Orders   int `json:"orders"`
	Mocks    int `json:"mocks"`
	Handling int `json:"handling"`
}

type us3CrossClientHTTPFact struct {
	Phase      string `json:"phase"`
	Step       string `json:"step"`
	Generation uint64 `json:"generation"`
	Path       string `json:"path"`
	Status     int    `json:"status"`
	RequestID  string `json:"request_id"`
	PaymentID  string `json:"payment_id"`
	Result     string `json:"result,omitempty"`
}

type us3CrossClientEvidenceBase struct {
	Schema           string                   `json:"schema"`
	Phase            string                   `json:"phase"`
	ACounts          us3CrossClientRows       `json:"a_counts"`
	BCounts          us3CrossClientRows       `json:"b_counts"`
	UniqueRequestIDs bool                     `json:"unique_request_ids"`
	HTTP             []us3CrossClientHTTPFact `json:"http"`
}

type us3CrossClientReadIsolationEvidence struct {
	us3CrossClientEvidenceBase
	AGeneration          uint64                         `json:"a_generation"`
	BGeneration          uint64                         `json:"b_generation"`
	AObserver            us3CrossClientObserverEvidence `json:"a_observer"`
	BObserver            us3CrossClientObserverEvidence `json:"b_observer"`
	AOrderFactsUnchanged bool                           `json:"a_order_mock_handling_unchanged"`
	BNotFoundQueries     int                            `json:"b_not_found_queries"`
}

type us3CrossClientSameBusinessKeyEvidence struct {
	us3CrossClientEvidenceBase
	SameBusinessOrderNo   bool                           `json:"same_business_order_no"`
	BusinessOrderNoSHA256 string                         `json:"business_order_no_sha256"`
	APaymentID            string                         `json:"a_payment_id"`
	BPaymentID            string                         `json:"b_payment_id"`
	PaymentIDsDistinct    bool                           `json:"payment_ids_distinct"`
	AAmount               int64                          `json:"a_amount"`
	BAmount               int64                          `json:"b_amount"`
	AGeneration           uint64                         `json:"a_generation"`
	BGeneration           uint64                         `json:"b_generation"`
	AObserver             us3CrossClientObserverEvidence `json:"a_observer"`
	BObserver             us3CrossClientObserverEvidence `json:"b_observer"`
	AFactsUnchanged       bool                           `json:"a_facts_unchanged"`
	BFactsUnchanged       bool                           `json:"b_facts_unchanged"`
	SelfQueries           int                            `json:"self_queries"`
	CrossClientNotFound   int                            `json:"cross_client_not_found"`
}

type us3CrossClientUnknownIsolationEvidence struct {
	us3CrossClientEvidenceBase
	AUnknownPaymentID      string                         `json:"a_unknown_payment_id"`
	BUnknownPaymentID      string                         `json:"b_unknown_payment_id"`
	AUnknownBusinessSHA256 string                         `json:"a_unknown_business_order_no_sha256"`
	BUnknownBusinessSHA256 string                         `json:"b_unknown_business_order_no_sha256"`
	AGeneration            uint64                         `json:"a_generation"`
	BGeneration            uint64                         `json:"b_generation"`
	AObserver              us3CrossClientObserverEvidence `json:"a_observer"`
	BObserver              us3CrossClientObserverEvidence `json:"b_observer"`
	AFactsUnchanged        bool                           `json:"a_unknown_facts_unchanged"`
	BFactsUnchanged        bool                           `json:"b_unknown_facts_unchanged"`
	UnknownHandlingRecords int                            `json:"unknown_handling_records"`
	CrossClientNotFound    int                            `json:"cross_client_not_found"`
	CrossClientSelfQueries int                            `json:"cross_client_self_queries"`
}

type us3CrossClientRecorder struct {
	artifacts *harness.Artifacts
	facts     []us3CrossClientHTTPFact
}

func (r *us3CrossClientRecorder) recordHTTP(t *testing.T, phase, step, path string, generation uint64, response *http.Response, requestID, paymentID, result string) {
	t.Helper()
	if response == nil || requestID == "" {
		t.Fatal("US3 cross-client HTTP observation is incomplete")
	}
	r.facts = append(r.facts, us3CrossClientHTTPFact{
		Phase:      phase,
		Step:       step,
		Generation: generation,
		Path:       path,
		Status:     response.StatusCode,
		RequestID:  requestID,
		PaymentID:  paymentID,
		Result:     result,
	})
	if err := r.artifacts.RecordHTTP(harness.HTTPObservation{
		Generation:     generation,
		Status:         response.StatusCode,
		RequestID:      requestID,
		PaymentOrderID: paymentID,
		Result:         result,
	}); err != nil {
		t.Fatal("US3 cross-client HTTP artifact record failed")
	}
}

func (r *us3CrossClientRecorder) requireUniqueRequestIDs(t *testing.T) bool {
	t.Helper()
	seen := make(map[string]bool, len(r.facts))
	for _, fact := range r.facts {
		if seen[fact.RequestID] {
			t.Fatalf("US3 cross-client reused request id across %d HTTP observations at step %q", len(r.facts), fact.Step)
		}
		seen[fact.RequestID] = true
	}
	return true
}

func (r *us3CrossClientRecorder) countStatus(phase string, status int) int {
	count := 0
	for _, fact := range r.facts {
		if fact.Phase == phase && fact.Status == status {
			count++
		}
	}
	return count
}

func (r *us3CrossClientRecorder) factsForPhase(phase string) []us3CrossClientHTTPFact {
	facts := make([]us3CrossClientHTTPFact, 0, len(r.facts))
	for _, fact := range r.facts {
		if fact.Phase == phase {
			facts = append(facts, fact)
		}
	}
	return facts
}

func us3RequireCrossClientCalls(t *testing.T, observer *harness.Observer, generation, wantPayment, wantQuery uint64) us3CrossClientObserverEvidence {
	t.Helper()
	receipt, counts, ok := observer.SealedGeneration(generation)
	if !ok {
		t.Fatalf("US3 cross-client generation %d is not independently sealed", generation)
	}
	if receipt.Generation != generation {
		t.Fatalf("US3 cross-client generation receipt mismatch: %+v", receipt)
	}
	if counts.Payment != wantPayment || counts.Query != wantQuery {
		t.Fatalf("US3 cross-client generation %d calls mismatch: payment=%d want=%d query=%d want=%d",
			generation, counts.Payment, wantPayment, counts.Query, wantQuery)
	}
	snapshot, ok := observer.QueryApplications(generation)
	if !ok || !snapshot.Trusted || len(snapshot.Applications) != 0 || snapshot.ApplyCount != 0 {
		t.Fatalf("US3 cross-client generation %d query applications are not empty/trusted: %+v", generation, snapshot)
	}
	return us3CrossClientObserverEvidence{
		Generation:        generation,
		Trusted:           snapshot.Trusted,
		PaymentCalls:      counts.Payment,
		QueryCalls:        counts.Query,
		QueryApplications: len(snapshot.Applications),
		QueryApplyCount:   snapshot.ApplyCount,
		ReceiptLastSeq:    receipt.LastSeq,
	}
}
