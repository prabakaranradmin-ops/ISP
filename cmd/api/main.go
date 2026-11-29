// Command api runs the BSS/OSS HTTP API and the subscriber self-service portal.
//
// Wires the persistence layer, the live session store and the AES key store
// into the route handlers, then serves the API over HTTPS on API_ADDR and
// Prometheus metrics on METRICS_ADDR.
//
// IDD §8.1 | API §7
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/maaransoft/isp-bss-oss/internal/envfile"
	"github.com/maaransoft/isp-bss-oss/internal/jobqueue"
	"github.com/maaransoft/isp-bss-oss/internal/middleware"
	"github.com/maaransoft/isp-bss-oss/internal/winservice"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/rs/zerolog/log"

	"github.com/maaransoft/isp-bss-oss/internal/api"
	"github.com/maaransoft/isp-bss-oss/internal/archive"
	"github.com/maaransoft/isp-bss-oss/internal/billing"
	"github.com/maaransoft/isp-bss-oss/internal/cache"
	"github.com/maaransoft/isp-bss-oss/internal/config"
	"github.com/maaransoft/isp-bss-oss/internal/db"
	"github.com/maaransoft/isp-bss-oss/internal/health"
	"github.com/maaransoft/isp-bss-oss/internal/hotspot"
	"github.com/maaransoft/isp-bss-oss/internal/inventory"
	"github.com/maaransoft/isp-bss-oss/internal/notifications"
	"github.com/maaransoft/isp-bss-oss/internal/partner"
	"github.com/maaransoft/isp-bss-oss/internal/portal"
	"github.com/maaransoft/isp-bss-oss/internal/portalui"
	"github.com/maaransoft/isp-bss-oss/internal/staffui"
	"github.com/maaransoft/isp-bss-oss/internal/svclog"
	"github.com/maaransoft/isp-bss-oss/internal/tr069"
	"github.com/maaransoft/isp-bss-oss/internal/walledgarden"
	"github.com/maaransoft/isp-bss-oss/pkg/chromium"
	"github.com/maaransoft/isp-bss-oss/pkg/crypto"
	"github.com/maaransoft/isp-bss-oss/pkg/tlscert"
)

const (
	readTimeout     = 15 * time.Second
	writeTimeout    = 30 * time.Second
	idleTimeout     = 60 * time.Second
	shutdownTimeout = 15 * time.Second
	// tlsValidity is deliberately long. The certificate is self-signed with
	// no ACME renewal path (see pkg/tlscert), so a short validity would only
	// force an operator to re-trust it by hand on a schedule nobody asked
	// for, with no security benefit — nothing is validating this chain.
	tlsValidity = 10 * 365 * 24 * time.Hour

	// serviceName is the Windows service name register_services.ps1
	// registers this binary under. It doubles as the Event Log source
	// winservice.Fatal writes a startup failure to when there is no
	// console to print one to.
	serviceName = "ISPBSSApi"
)

func main() {
	envFile := flag.String("env-file", os.Getenv("ISP_ENV_FILE"),
		"dotenv file to load before reading configuration (for Windows services, which start with no shell to source app.env)")
	flag.Parse()

	if err := envfile.Load(*envFile); err != nil {
		fmt.Fprintf(os.Stderr, "api: %v\n", err)
		os.Exit(1)
	}

	// Under the Service Control Manager there is no SIGTERM and no console
	// — the SCM sends stop requests on its own channel and winservice.Run
	// bridges that to the same ctx cancellation run() already expected.
	// Interactively, ctx is cancelled by Ctrl+C or SIGTERM exactly as
	// before; the two paths converge back into the one run(ctx) below.
	if winservice.IsWindowsService() {
		if err := winservice.Run(serviceName, run); err != nil {
			winservice.Fatal(serviceName, err)
			os.Exit(1)
		}
		return
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx); err != nil {
		// zerolog is configured inside run(); if it failed before that, stderr
		// is the only channel guaranteed to work.
		fmt.Fprintf(os.Stderr, "api: %v\n", err)
		os.Exit(1)
	}
}

// archiveS3Config maps the ARCHIVE_S3_* settings onto the store's own config.
func archiveS3Config(cfg *config.Config) archive.S3Config {
	return archive.S3Config{
		Endpoint:        cfg.ArchiveS3Endpoint,
		Bucket:          cfg.ArchiveS3Bucket,
		Prefix:          cfg.ArchiveS3Prefix,
		AccessKeyID:     cfg.ArchiveS3AccessKey,
		SecretAccessKey: cfg.ArchiveS3SecretKey,
		Region:          cfg.ArchiveS3Region,
		UseSSL:          cfg.ArchiveS3UseSSL,
	}
}

func run(ctx context.Context) error {
	cfg, err := config.Load("api")
	if err != nil {
		return err
	}
	svclog.Configure(cfg, "api")

	log.Info().Interface("config", cfg.Redact()).Msg("api: starting")

	// ── Dependencies ────────────────────────────────────────────────────────

	database, err := db.Connect(ctx, dbConfig(cfg))
	if err != nil {
		return fmt.Errorf("connect to PostgreSQL: %w", err)
	}
	defer database.Close()

	// FR-OBS-006: persist the audit entries middleware.Audit already
	// logs, to the append-only staff_audit_log. Wired in both binaries
	// because both audit — an action taken through the API and one taken
	// by a background pass are equally part of the trail.
	//
	// A failure to persist is logged and swallowed inside Audit: the log
	// line is written first and unconditionally, so an audit write must
	// never be able to fail the action it is recording.
	middleware.SetAuditSink(database.Audit())
	log.Info().Msg("api: PostgreSQL connected")

	keyStore, err := crypto.LoadKeyStore(cfg.AESKeyStoreURL)
	if err != nil {
		return fmt.Errorf("load AES key store: %w", err)
	}
	log.Info().Str("active_version", keyStore.ActiveVersion()).Msg("api: key store loaded")

	// Encrypts webhook signing secrets at rest (FR-API-002). Built once at
	// startup so a broken key store fails here rather than on the first
	// partner registration.
	encryptor, err := crypto.NewAESEncryptor(keyStore)
	if err != nil {
		return fmt.Errorf("build AES encryptor: %w", err)
	}

	// Live session state, written by radiusd's accounting path and read here
	// for the health endpoint and the portal's live-usage panel. Postgres
	// rather than Redis since the move off Docker — see internal/cache's
	// package doc.
	sessions := cache.NewSessionStore(database.Pool())

	// The API enqueues session-control (PoD/CoA) tasks for the radiusd worker
	// pool to execute; it never talks RADIUS itself. The queue is a table in
	// the same PostgreSQL (internal/jobqueue), so a task and the row whose
	// change scheduled it commit against the same database.
	taskClient := jobqueue.NewClient(database.Pool())
	defer taskClient.Close() //nolint:errcheck

	// PDF generation is optional, the same rule Razorpay below follows:
	// GetInvoicePDF reports 503 rather than the process refusing to start
	// when no browser is found. pkg/chromium.Locate auto-detects Microsoft
	// Edge or Google Chrome when CHROMIUM_PATH is unset — invoice PDFs no
	// longer go to a Gotenberg container, there is nowhere left to run one.
	var (
		pdfGen     api.PDFGenerator
		receiptPDF api.ReceiptPDFGenerator // FR-BIL-021, same browser
		cafPDF     api.CAFPDFGenerator     // FR-DOC-002, same browser again
	)
	if chromiumPath, err := chromium.Locate(cfg.ChromiumPath); err != nil {
		log.Warn().Err(err).Msg("api: no Chromium-based browser found — invoice PDF downloads will return 503")
	} else {
		client := billing.NewInvoicePDFClient(chromiumPath)
		pdfGen, receiptPDF, cafPDF = client, client, client
		log.Info().Str("path", chromiumPath).Msg("api: invoice PDF renderer configured")
	}

	// Razorpay order creation is optional: /portal/renew reports 503 rather
	// than the process refusing to start when credentials are not configured.
	var razorpayClient portal.RazorpayOrderCreator
	switch {
	case cfg.MockGatewayURL != "":
		// See cmd/mockgateway. The client is real and its request/response
		// handling still runs; only the endpoint is local. Payment itself
		// still arrives through the signed webhook — scripts/mockpay sends
		// one — so the HMAC verification, wallet credit, commission
		// settlement and GL posting are all exercised for real.
		mockRzp := billing.NewRazorpayClient("rzp_test_mock", "mock-secret")
		mockRzp.SetBaseURL(cfg.MockGatewayURL + "/v1/payment_links")
		razorpayClient = mockRzp
		log.Warn().Str("url", cfg.MockGatewayURL).
			Msg("api: MOCK_GATEWAY_URL set — Razorpay is being SIMULATED, no real payment link is created")
	case cfg.RazorpayKeyID != "" && cfg.RazorpayKeySecret != "":
		razorpayClient = billing.NewRazorpayClient(cfg.RazorpayKeyID, cfg.RazorpayKeySecret)
		log.Info().Msg("api: Razorpay payment link client configured")
	default:
		log.Warn().Msg("api: RAZORPAY_KEY_ID/RAZORPAY_KEY_SECRET unset — /portal/renew will return 503")
	}

	// ── Handlers ────────────────────────────────────────────────────────────

	walletSvc := billing.NewWalletService(database.Billing())

	// Built before the API handler so it can be passed in as a dependency:
	// registering it on the mux afterwards would place it outside the API's
	// authorisation middleware.
	healthHandler := health.NewHandler(database.Health(), sessions)

	// Document archival (FR-DOC-001) and its read side (FR-DOC-003). Only
	// cmd/radiusd had an Archiver, which is why the retrieval and
	// verify-on-read that internal/archive has had all along was
	// unreachable: nothing in the API process could call it. Nil when
	// ARCHIVE_DIR is unset, and every path that uses it answers a readable
	// 503 rather than panicking.
	var docArchiver *archive.Archiver
	archiveStore, err := archive.NewStore(cfg.ArchiveDir, archiveS3Config(cfg))
	if err != nil {
		return fmt.Errorf("document archive storage: %w", err)
	}
	if archiveStore != nil {
		docArchiver = archive.NewArchiver(archiveStore, database.Archive())
		log.Info().Str("backend", archive.Describe(cfg.ArchiveDir, archiveS3Config(cfg))).
			Msg("api: document archival enabled; invoices are archived on render and retrievable with checksum verification")
	} else {
		log.Warn().Msg("api: neither ARCHIVE_DIR nor ARCHIVE_S3_BUCKET is set — documents are not archived and the Documents screen will say so")
	}

	// Captive-portal branding (FR-HSP-004), shared by the hotspot handler
	// that serves it and the API handler whose saves invalidate it. Built
	// here, before either, because both need the same instance — two caches
	// would mean a console save invalidating one while visitors were served
	// from the other.
	portalBranding := hotspot.NewBrandingCache(database.Hotspot())

	// One inventory store for the API and the console, metered so the CPE
	// metrics follow every write whichever screen made it (FR-INV-003), and
	// refreshed now so the low-stock gauge is right before the first write
	// rather than reading 0 until somebody issues a device.
	inventoryStore := inventory.NewMetered(database.Inventory())
	inventoryStore.Refresh(ctx)

	apiHandler := api.NewHandler(api.HandlerDeps{
		DB:       database.API(),
		KYC:      database.API(),
		Wallet:   walletSvc,
		KeyStore: keyStore,

		Ledger:   database.Billing(),
		Sessions: sessions,
		// Session history, for a status or plan change on a session the
		// live-session cache has aged out.
		OpenSessions: database.FUP(),
		SessionCtl:   database.FUP(),
		Tasks:        taskClient,
		Invoices:     database.Billing(),
		PDF:          pdfGen,
		Tickets:      database.Tickets(),
		LEA:          database.FUP(),
		LEAAudit:     database.FUP(),
		// Franchise/LCO (FR-FRN-003..006). RevenueStore satisfies both:
		// the commission engine and the P&L reporting read the same tables.
		Franchises:       database.Revenue(),
		SubscriberLister: database.Revenue(),
		// Subscriber lifecycle (FR-LC-001..003, FR-BIL-010..011). APIStore
		// satisfies LifecycleQuerier; BillingStore satisfies RefundQuerier
		// (it already owns wallet_ledgers, which payment_refunds references).
		Lifecycle: database.API(),
		Refunds:   database.Billing(),
		// Credit notes (FR-BIL-012): issued by BillingStore on approval, in
		// one transaction with the wallet credit and GL reversal.
		CreditNotes: database.Billing(),
		// Cheque bounce reversal (FR-BIL-014).
		Cheques: database.Billing(),
		// Grace extensions and dunning timing (FR-BIL-016/017).
		Dunning: database.Billing(),
		// Proforma invoices (FR-BIL-018), taxed against the supplier's state.
		Proformas:   database.Billing(),
		Diagnostics: database.Billing(),
		BillingRuns: database.Billing(),
		// Product catalogue and the charges attached to subscribers
		// (FR-BIL-022), billed as GST-correct invoice lines by the
		// auto-renewal scanner in cmd/radiusd.
		Products: database.Billing(),
		// Scheduled plan changes (FR-BIL-023); applied by that same
		// scanner, which prices the cycle on the new plan.
		PlanChanges: database.Billing(),
		// IP pools and static addresses (FR-NET-005). On NASStore because
		// a pool is part of the router estate, even though an assignment
		// can carry a catalogue charge.
		IPPools: database.NAS(),
		// Reusable bandwidth profiles (FR-CAT-002) live on the same store as
		// the rest of the router estate.
		Bandwidth: database.NAS(),
		// Named subscriber groups (FR-GRP-001) sit on the revenue store
		// beside franchises: both are named sets of subscribers, and the
		// group filter and the franchise filter are read by the same
		// directory and announcement queries.
		Groups: database.Revenue(),
		// Archived documents (FR-DOC-003). The row reads come from the
		// store; retrieval and the invoice write go through the Archiver,
		// which is what performs the checksum comparison. Separate fields
		// so the console's read path cannot reach the purge sweep.
		// The application form (FR-DOC-002) reads its facts from APIStore
		// and prints through the same InvoicePDFClient as invoices and
		// receipts, so there is one PDF path to keep working.
		CAFDB:        database.API(),
		CAFPDF:       cafPDF,
		DocArchives:  database.Archive(),
		DocRetriever: docArchiverOrNil(docArchiver),
		DocArchiver:  invoiceArchiverOrNil(docArchiver),
		// Per-plan RADIUS reply attributes (FR-CAT-004), same store.
		ReplyAttributes: database.NAS(),
		// Multi-tier fair-use policies and data top-ups (FR-CAT-003) sit on
		// the FUP store, beside the scanner queries that read them.
		FUPPolicies: database.FUP(),
		// Field payment collection (FR-COL-001) sits on the billing store,
		// beside the payment path it records through.
		Collection: database.Billing(),
		// Payment-gateway orders and callbacks (FR-PAY-001), recorded
		// whether or not they credit a wallet.
		GatewayLog: database.GatewayLog(),
		// Payment receipts (FR-BIL-021), headed with the supplier's name.
		Receipts:   database.Billing(),
		ReceiptPDF: receiptPDF,
		GSTSupplier: billing.Supplier{
			GSTIN: cfg.GSTSupplierGSTIN, State: cfg.GSTHomeState, Name: cfg.GSTSupplierName,
		},
		GSTHomeState: cfg.GSTHomeState,
		SubCache:     &subCacheInvalidator{verifiers: database.VerifierCache()},
		// Task & approval workflows (FR-WFL-001..002). WorkflowStore
		// satisfies both queriers — approvals and field tasks share a
		// migration and a store, but nothing else.
		Approvals:  database.Workflow(),
		FieldTasks: database.Workflow(),
		// CRM lead pipeline and CPE inventory (FR-CRM, FR-INV). Separate
		// stores: they share a migration and the conversion moment, nothing
		// else.
		Leads:     database.CRM(),
		Inventory: inventoryStore,
		// Announcements and push-token registration (FR-ANN, FR-NOTIF-013).
		Announcements: database.Announcements(),
		PushTokens:    database.Notifications(),
		// EAP-MSCHAPv2 enrolment (FR-AAA-006).
		EAPEnrolment: database.API(),
		Credentials:  database.API(),
		// TR-069 remote control (FR-CPE-003).
		CPEControl: database.TR069(),
		// Partner API and webhooks (FR-API-001..003 | MDS §4.22). Partners and
		// PartnerAuth are the same store behind two interfaces: one for
		// management, one for the authentication middleware, kept separate so a
		// handler cannot reach the authenticator by accident.
		Partners:        database.Partner(),
		PartnerAuth:     database.Partner(),
		SecretEncryptor: encryptor,
		// Fans lifecycle events out to subscribed partner endpoints. Emission
		// never fails the operation that triggered it — a third party's
		// configuration must not be able to break subscriber creation.
		Events: partner.NewEmitter(database.Partner(), taskClient),
		// Hotspot voucher issuance and MAB device registration (FR-HSP-001..002).
		// The same store backs the captive portal below; the split is in the
		// interfaces, not the data — staff can mint what the public portal can
		// only redeem.
		Hotspot: database.Hotspot(),
		// NAS inventory management (FR-NAS-001..004). Removes the direct-SQL
		// prerequisite for registering a NAS and for turning on allow_mab, which
		// a hotspot deployment cannot do without.
		NAS: database.NAS(),
		// Report export and scheduling (FR-RPT-002). The views existed since
		// migration 032 with no HTTP surface serving them; Archives backs the
		// status lookup for a queued export, which is delivered into the same
		// archival storage FR-DOC-001 built.
		Reports:     database.Reporting(),
		Archives:    database.Archive(),
		Procurement: database.Procurement(),
		// The supplier master both Inventory and Procurement write through
		// (FR-INV-004 | migration 071).
		Vendors: database.Vendors(),
		// Captive-portal branding (FR-HSP-004). BrandingCache is the same
		// instance the hotspot handler below reads, so a save from the
		// console invalidates exactly the copy the portal is serving.
		PortalBranding: database.Hotspot(),
		BrandingCache:  portalBranding,
		GeneralLedger:  database.Ledger(),
		Health:         http.HandlerFunc(healthHandler.GetSubscriberHealth),

		RazorpayWebhookSecret: cfg.RazorpayWebhookSecret,
		// The subscriber-facing JSON routes verify portal tokens, which are
		// signed with this key and not cfg.JWTSecret — the same key
		// portalHandler and portalUIHandler below are given.
		PortalJWTSecret: cfg.PortalJWTSecret,
	})

	portalHandler := portal.NewHandler(
		database.Portal(),
		sessions.Portal(),
		database.Portal(),
		database.Portal(),
		razorpayClient,
		cfg.PortalJWTSecret,
	)
	// FR-PAY-001: the orders the portal asks the gateway for, recorded
	// whether or not one is created — a subscriber who says "it wouldn't
	// let me pay" otherwise leaves no trace at all.
	portalHandler.SetGatewayLogger(database.GatewayLog())

	portalUIHandler := portalui.NewHandler(portalui.Deps{
		Subscribers:    database.Portal(),
		Sessions:       sessions.Portal(),
		SessionHistory: database.Portal(),
		Invoices:       database.Billing(),
		PDF:            pdfGen,
		// Subscribers' own payment receipts (FR-BIL-021).
		Payments:   database.Billing(),
		ReceiptPDF: receiptPDF,
		Supplier: billing.Supplier{
			GSTIN: cfg.GSTSupplierGSTIN, State: cfg.GSTHomeState, Name: cfg.GSTSupplierName,
		},
		Razorpay:      razorpayClient,
		Tickets:       database.Portal(),
		Notifications: database.Portal(),
		JWTSecret:     cfg.PortalJWTSecret,
	})

	// Operations console. It signs sessions with the API JWT secret, not the
	// portal one, so the token it issues is exactly what the JSON API validates
	// — the console cannot grant reach the API would refuse.
	staffUIHandler := staffui.NewHandler(staffui.HandlerDeps{
		Staff:       database.Staff(),
		Subscribers: database.API(),
		Health:      database.Health(),
		Sessions:    sessions.Portal(),
		Billing:     database.Billing(),
		Tickets:     staffTicketStore{portal: database.Portal(), admin: database.Tickets()},
		LEA:         database.FUP(),
		Revenue:     database.Revenue(),
		Catalogue:   database.Catalogue(),
		GSTR1:       database.Billing(),
		GSTSupplier: billing.Supplier{
			GSTIN: cfg.GSTSupplierGSTIN,
			State: cfg.GSTHomeState,
			Name:  cfg.GSTSupplierName,
		},
		// The API handler itself, not a store: creating a subscriber from
		// the console has to hash the password, encrypt KYC and write the
		// audit entry exactly as the API route does, and apiHandler owns
		// that path (api.ProvisionSubscriber).
		SubscriberCreator: apiHandler,
		// Same encryptor instance internal/api's NAS handlers use, so a
		// secret saved from the console decrypts identically to one saved
		// through the JSON API.
		NAS:             database.NAS(),
		SecretEncryptor: encryptor,
		Demo:            database.Demo(),
		TicketCreator:   database.Tickets(),
		InvoiceSeeder:   database.Billing(),
		SpeedOverride:   database.FUP(),
		// Same *api.Handler instance as SubscriberCreator above: the console
		// bulk toolbar calls straight into its exported *ForMany methods,
		// not a second copy of the plan-change/status/credit/notify logic.
		BulkActions: apiHandler,
		// Same *api.Handler: the view/reset-password card decrypts and reveals
		// the recoverable password copy through the API's credential logic, not
		// a second copy of it.
		Credentials: apiHandler,
		Tasks:       taskClient,
		JWTSecret:   cfg.JWTSecret,
		// Same *db.RevenueStore instance as Revenue above — it already
		// implements FranchiseStore, so the Franchises screen needs no
		// store of its own.
		Franchises: database.Revenue(),
		// The same metered store the API uses: a console issuance moves the
		// same metrics an API one does.
		Inventory: inventoryStore,
		// Same *db.ReportingStore instance already wired for internal/api.
		Reporting: database.Reporting(),
		// Same *db.WorkflowStore instance already wired for internal/api.
		FieldTasks: database.Workflow(),
		Approvals:  database.Workflow(),
		// The API handler itself, same as SubscriberCreator/BulkActions:
		// approving a request runs real wallet-credit/refund/terminate
		// logic behind stores only internal/api holds.
		ApprovalExecutor: apiHandler,
		// Same *db.ProcurementStore instance already wired for internal/api.
		Procurement: database.Procurement(),
		// The API handler itself, like ApprovalExecutor above: the console's
		// vendor screen has to validate and audit exactly as the API does,
		// because "who entered this GSTIN" is a question asked of the trail
		// without caring which screen it came from (FR-INV-004).
		Vendors: apiHandler,
		// Through the API handler for the same reason as Vendors: a change to
		// what strangers see on the captive portal is audited one way.
		PortalBranding: apiHandler,
		// Same *db.NASStore as NAS above; the poller writing to it runs in
		// radiusd (FR-NET-006).
		Traffic: database.NAS(),
		// Same *db.LedgerStore instance already wired for internal/api.
		GeneralLedger: database.Ledger(),
		// Same *db.HotspotStore instance already wired for internal/api.
		VoucherCommissions: database.Hotspot(),
		// Same *db.NASStore instance already wired as NAS above.
		NetworkHealth: database.NAS(),
		// Home dashboard and the subscriber directory's filters/search.
		Console: database.Console(),
		// The API handler itself: a console disconnect runs the API's own
		// PoD enqueue and audit entry.
		Disconnector: apiHandler,
		// Same instance: the console serves the API's own invoice PDF.
		InvoicePDF: apiHandler,
		// Same instance: the console runs the API's own lead pipeline rules.
		Leads: apiHandler,
		// Same instance: console CPE actions queue the API's own RPCs.
		CPE: apiHandler,
		// Compose/send through the API's own claim and fan-out; the reach
		// estimate from the console store.
		Announcer: apiHandler,
		Audience:  database.Console(),
		// Credit-note requests go through the API's approval workflow.
		CreditNotes: apiHandler,
		Dunning:     apiHandler,
		// Shown on the dunning screen, which promises the payment-page
		// redirect, so an operator can see whether this server does it.
		WalledGarden: staffui.WalledGardenInfo{Addr: cfg.WalledGardenAddr, RedirectURL: cfg.WalledGardenRedirectURL},
		// The connection-limit report on the Sessions screen, and whether
		// radiusd is enforcing it (same app.env, so the same setting).
		ConnectionLimits:    database.FUP(),
		ConnectionLimitMode: cfg.ConnectionLimitMode,
		Proformas:           apiHandler,
		Diagnostics:         apiHandler,
		BillingRuns:         apiHandler,
		Receipts:            apiHandler,
		// Product catalogue and subscriber charges (FR-BIL-022) through the
		// API handler, so the console validates, audits and counts exactly
		// as the API does.
		Products:    apiHandler,
		PlanChanges: apiHandler,
		IPPools:     apiHandler,
		Bandwidth:   apiHandler,
		Groups:      apiHandler,
		ReplyAttrs:  apiHandler,
		FUPPolicies: apiHandler,
		Collection:  apiHandler,
		Documents:   apiHandler,
		CAF:         apiHandler,
		Audit:       database.Audit(),
		AuthLog:     database.AuthLog(),
		GatewayLog:  database.GatewayLog(),
		// Counter payments and cheque bounces through the API's own path.
		Payments: apiHandler,
	})

	// Captive portal (FR-HSP-001 | MDS §4.23). Unauthenticated by necessity —
	// its visitors have no account and no network yet — so the attempt limiter
	// is not optional: an unconfigured one makes the portal return 503 rather
	// than accept unmetered guesses at the voucher space.
	hotspotHandler := hotspot.NewHandler(hotspot.Deps{
		Grants:      database.Hotspot(),
		Subscribers: database.Portal(),
		Limiter:     hotspot.NewLimiter(),
		Branding:    portalBranding,
	})

	notificationWebhook := notifications.NewWebhookHandler(
		database.Notifications(), cfg.WhatsAppAppSecret, cfg.WhatsAppWebhookVerifyToken)

	mux := http.NewServeMux()
	apiHandler.RegisterRoutes(mux, cfg.JWTSecret)
	portalHandler.RegisterRoutes(mux)
	portalUIHandler.RegisterRoutes(mux)
	staffUIHandler.RegisterRoutes(mux)
	hotspotHandler.RegisterRoutes(mux)

	// Meta delivery callbacks: GET is the subscription handshake, POST carries
	// delivery statuses. Both are HMAC- or token-verified, never JWT.
	//
	// Both verbs are on one URL because that is how Meta works and what the
	// API contract publishes: the operator configures a single callback URL
	// and Meta sends the handshake and the events to it. This served POST
	// only at /webhooks/whatsapp/status, so configuring the documented URL
	// passed the handshake and then dropped every delivery status with a 404
	// — silently, since Meta retries and then gives up, and
	// notification_log.delivery_status simply never advanced past "sent"
	// (FR-NOTIF-011). /status stays registered because it is what the
	// previous instructions said to configure.
	mux.HandleFunc("GET /webhooks/whatsapp", notificationWebhook.Verify)
	mux.HandleFunc("POST /webhooks/whatsapp", notificationWebhook.HandleDeliveryStatus)
	mux.HandleFunc("POST /webhooks/whatsapp/status", notificationWebhook.HandleDeliveryStatus)

	// TR-069 ACS (FR-CPE-001..003 | MDS §4.19). No JWT: CWMP devices
	// authenticate with their own HTTP credentials, not staff tokens, and
	// the endpoint is CPE-initiated by protocol design. It identifies the
	// device from the Inform's serial number and manages only devices it
	// already knows or chooses to record.
	acs := tr069.NewACS(database.TR069())
	mux.Handle("POST /tr069", acs)

	mux.HandleFunc("GET /readyz", readinessHandler(database))

	// ── Servers ─────────────────────────────────────────────────────────────

	// TLS is terminated here rather than by a reverse proxy in front. On
	// Docker Compose that was Caddy's job (config/caddy/Caddyfile, which
	// pinned `protocols tls1.3` for NFR-SEC-001); a single-machine native
	// install has no proxy container to run, and net/http serves TLS
	// directly. MinVersion TLS 1.3 reproduces that pin exactly — Go's
	// crypto/tls offers nothing newer that this could accidentally allow.
	cert, err := tlscert.LoadOrGenerate(cfg.TLSCertDir,
		[]string{cfg.TLSHostname, "localhost", "127.0.0.1"}, tlsValidity)
	if err != nil {
		return fmt.Errorf("TLS certificate: %w", err)
	}
	log.Info().Str("dir", cfg.TLSCertDir).Str("hostname", cfg.TLSHostname).
		Msg("api: TLS certificate ready (self-signed)")

	apiServer := &http.Server{
		Addr: cfg.APIAddr,
		// Framing policy on every response, console and portal alike: see
		// middleware.DenyCrossOriginFraming.
		Handler:           requestLogger(middleware.DenyCrossOriginFraming(mux)),
		ReadTimeout:       readTimeout,
		ReadHeaderTimeout: readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
		TLSConfig: &tls.Config{
			MinVersion:   tls.VersionTLS13,
			Certificates: []tls.Certificate{cert},
		},
	}

	metricsMux := http.NewServeMux()
	// FR-OBS-001: Prometheus /metrics — RADIUS auth latency histograms, CoA
	// ACK rates, active sessions and FUP breaches are registered against the
	// default registry this serves.
	metricsMux.Handle("GET /metrics", promhttp.Handler())
	metricsServer := &http.Server{
		Addr:              cfg.MetricsAddr,
		Handler:           metricsMux,
		ReadHeaderTimeout: readTimeout,
	}

	// The walled garden's payment-page redirector (FR-BIL-004). Plain HTTP,
	// deliberately: it answers whatever page a soft-suspended subscriber's
	// browser tried to open, after the router rewrote that request's
	// destination (deploy/mikrotik/walled-garden.rsc). The browser asked for
	// some other site, so no certificate this server holds could answer it;
	// all it does is send them on to the portal, which is HTTPS. Off unless
	// WALLED_GARDEN_ADDR is set.
	var gardenServer *http.Server
	if cfg.WalledGardenAddr != "" {
		gardenServer, err = walledgarden.NewServer(cfg.WalledGardenAddr, cfg.WalledGardenRedirectURL)
		if err != nil {
			return fmt.Errorf("walled garden: %w", err)
		}
	}

	errCh := make(chan error, 3)

	if gardenServer != nil {
		go func() {
			log.Info().Str("addr", cfg.WalledGardenAddr).Str("redirect", cfg.WalledGardenRedirectURL).
				Msg("api: walled-garden redirector listening (HTTP)")
			if err := gardenServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("walled-garden redirector: %w", err)
			}
		}()
	}

	go func() {
		log.Info().Str("addr", cfg.APIAddr).Msg("api: listening (HTTPS, TLS 1.3)")
		// Empty paths: the certificate and key are already in TLSConfig above.
		if err := apiServer.ListenAndServeTLS("", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("API server: %w", err)
		}
	}()

	go func() {
		log.Info().Str("addr", cfg.MetricsAddr).Msg("api: metrics listening")
		if err := metricsServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("metrics server: %w", err)
		}
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		log.Info().Msg("api: shutdown signal received")
	}

	// Drain in-flight requests before closing the pools they may still be using.
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer shutdownCancel()

	if err := apiServer.Shutdown(shutdownCtx); err != nil {
		log.Error().Err(err).Msg("api: graceful shutdown failed")
	}
	if err := metricsServer.Shutdown(shutdownCtx); err != nil {
		log.Error().Err(err).Msg("api: metrics shutdown failed")
	}
	if gardenServer != nil {
		if err := gardenServer.Shutdown(shutdownCtx); err != nil {
			log.Error().Err(err).Msg("api: walled-garden redirector shutdown failed")
		}
	}

	log.Info().Msg("api: stopped")
	return nil
}

// subCacheInvalidator used to delete a subscriber's RADIUS auth-cache entry
// from Redis after a lifecycle action (plan change, termination), so radiusd
// would reload it on the next Access-Request.
//
// That cache now lives in radiusd's own process memory (see
// internal/localcache), which this process cannot reach into — so this is a
// no-op, and invalidation falls back to what cache.SubscriberCache already
// documents as the backstop: its 60-second TTL. That is a bounded, already
// accounted-for delay rather than a regression in enforcement, because
// suspension does not rely on the cache expiring at all — it issues a
// Disconnect-Request, which takes effect immediately.
//
// Kept as a type rather than deleted so the api.HandlerDeps wiring and its
// SubCache interface stay intact: Phase 2 of the native port stands up
// Postgres LISTEN/NOTIFY for the job queue, and this becomes a NOTIFY the
// daemon subscribes to, closing the window to milliseconds.
//
// UPDATE (migration 046): half of this is no longer true. The subscriber
// auth cache is still process-local and still relies on its 60-second TTL,
// so the paragraph above stands for that. But the *fast-verifier* cache now
// has a shared PostgreSQL tier, and deleting a subscriber's row there is
// visible to radiusd immediately — so that half of the invalidation is
// exact rather than eventual.
//
// This matters most for the case the verifier's own design cannot cover.
// A password change self-invalidates, because the verifier is bound to the
// bcrypt hash and a changed hash can never match a stored MAC. A suspension
// or termination does not change the hash, so before this the cached
// verifier stayed usable for its remaining TTL — the fast path would keep
// answering for an account that had just been cut off. Now it does not.
type subCacheInvalidator struct {
	verifiers *db.VerifierCacheStore
}

func (s *subCacheInvalidator) InvalidateSubscriber(ctx context.Context, username string) error {
	if s.verifiers == nil {
		return nil
	}
	// Errors are returned to the caller, which already logs and continues:
	// the lifecycle action itself (suspend, terminate, password change) has
	// committed by this point and must not be failed or rolled back because
	// a cache entry outlived it by up to its TTL.
	return s.verifiers.DeleteByUsername(ctx, username)
}

// readinessHandler reports whether the backing store is reachable, so an
// orchestrator can withhold traffic from an instance that cannot serve it.
//
// Postgres only, and that is now the whole story: Redis used to be checked
// here too, and there is no longer a Redis to check — the caches and session
// state that made it load-bearing moved in-process or into Postgres, and the
// task queue followed (internal/jobqueue).
func readinessHandler(database *db.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()

		if err := database.Ping(ctx); err != nil {
			http.Error(w, "database unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ready"}`)) //nolint:errcheck
	}
}

// requestLogger records method, path, status and duration for every request.
func requestLogger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)

		// Only the path is logged, never the query string: LEA lookups and
		// webhook callbacks carry identifiers that must not reach logs.
		log.Info().
			Str("method", r.Method).
			Str("path", r.URL.Path).
			Int("status", rec.status).
			Dur("duration", time.Since(start)).
			Msg("http_request")
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func dbConfig(cfg *config.Config) db.Config {
	c := db.DefaultConfig(cfg.DBDSN)
	c.MaxConns = cfg.DBMaxConns
	c.MinConns = cfg.DBMinConns
	c.ConnectTimeout = cfg.DBConnTimeout
	return c
}

// staffTicketStore joins the two halves of ticket access the console needs:
// listing lives on PortalStore (it is the subscriber-scoped read) and the
// admin update lives on TicketStore. Adapting here keeps internal/staffui
// depending on one small interface rather than on two concrete stores.
type staffTicketStore struct {
	portal *db.PortalStore
	admin  *db.TicketStore
}

func (s staffTicketStore) ListTickets(ctx context.Context, subscriberID int) ([]portal.TicketEntry, error) {
	return s.portal.ListTickets(ctx, subscriberID)
}

func (s staffTicketStore) UpdateTicketAdmin(ctx context.Context, ticketID int, status *string, assignedTo *int, priority *string) (*api.TicketRecord, error) {
	return s.admin.UpdateTicketAdmin(ctx, ticketID, status, assignedTo, priority)
}

// docArchiverOrNil keeps a nil *archive.Archiver out of the interface field.
//
// Assigning a typed nil pointer to an interface yields a non-nil interface,
// so the handler's `if h.docRetriever == nil` guard would pass and the call
// would panic on a nil receiver. Returning an untyped nil is what makes
// "archival is not configured" detectable at the other end.
func docArchiverOrNil(a *archive.Archiver) api.DocumentRetriever {
	if a == nil {
		return nil
	}
	return a
}

func invoiceArchiverOrNil(a *archive.Archiver) api.InvoiceArchiver {
	if a == nil {
		return nil
	}
	return a
}
