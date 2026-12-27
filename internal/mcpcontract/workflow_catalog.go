package mcpcontract

const (
	GmailFullScope   = "https://mail.google.com/"
	GmailModifyScope = "https://www.googleapis.com/auth/gmail.modify"
	DocsWriteScope   = "https://www.googleapis.com/auth/documents"
	SheetsWriteScope = "https://www.googleapis.com/auth/spreadsheets"
	SlidesWriteScope = "https://www.googleapis.com/auth/presentations"
	// BusinessManageScope is the only OAuth scope Google documents for the
	// Business Profile account-management and business-information APIs.
	// It does not authorize write tool actions on its own.
	BusinessManageScope = "https://www.googleapis.com/auth/business.manage"
	// DriveFullScope is required to add permissions to files the app did not create.
	DriveFullScope = "https://www.googleapis.com/auth/drive"

	TagManagerReadScope    = "https://www.googleapis.com/auth/tagmanager.readonly"
	TagManagerEditScope    = "https://www.googleapis.com/auth/tagmanager.edit.containers"
	TagManagerPublishScope = "https://www.googleapis.com/auth/tagmanager.publish"
)

// WorkflowCatalog is opt-in authoring functionality, separate from the original
// curated read-only catalog. Each workflow has its own explicit write grant.
// The businessprofile reads are opt-in because Google discovery omits scopes
// for the mybusiness services; their actions use the canonical businessprofile policy namespace.
func WorkflowCatalog() []Definition {
	definitions := make([]Definition, 0, 14)
	definitions = append(definitions, []Definition{
		{Name: "mail_compose_prepare", Description: "Prepare a formatted email preview using a verified Gmail sending identity and optional signature and reply context. Does not save or send. Uses at most two API reads before retries.", Actions: []string{"gmail:workflow.prepare"}, Scopes: []string{GmailModifyScope, GmailFullScope}, AnyScope: true, Retry: SafeRead},
		{Name: "mail_compose_draft", Description: "Create a formatted Gmail draft after verifying the sending identity, signature and optional reply context. Requires explicit write grant. At most three API calls; never repeat blindly after unknown outcome.", Actions: []string{"gmail:workflow.draft"}, Scopes: []string{GmailModifyScope, GmailFullScope}, AnyScope: true, Retry: NonReplayableWrite},
		{Name: "mail_compose_send", Description: "Send a formatted email with verified Gmail sender, optional signature and derived reply headers. Requires explicit send authorization and write grant. Checks Sent for the same subject or any mail within 48h to outside recipients. Skips only exact internal recipient domains, independent of sender. Replies skip participants on the latest non-draft message only if it is from outside. Incomplete searches stop the send. After Sent review, sent_approval requires message_ids and a one-line reason. approval_ref is optional. Budget two calls, two more for a reply, up to two searches and one read per unreviewed candidate. Reconcile unknown outcomes, never replay.", Actions: []string{"gmail:workflow.send"}, Scopes: []string{GmailModifyScope, GmailFullScope}, AnyScope: true, Retry: NonReplayableWrite},
		{Name: "mail_draft_review", Description: "Show an existing Gmail draft for approval: addresses, every other header, every text part in full, the attachment list and the content digest. Refuses a draft it cannot show completely. Does not change or send the draft. One API call.", Actions: []string{"gmail:approved_draft_inspection"}, Scopes: []string{GmailModifyScope, GmailFullScope}, AnyScope: true, Retry: SafeRead},
		{Name: "mail_draft_send", Description: "Send an existing Gmail draft unchanged, only while its content still matches the digest from mail_draft_review that was approved. Requires the ID of that approval. An edit saved between the check and the send is not sent and is lost with the draft. Requires explicit send authorization and write grant. Checks Sent like mail_compose_send using the stored recipients and subject. After Sent review, sent_approval requires message_ids and a one-line reason. approval_ref is optional. Budget two calls, optional reply metadata, up to two searches and one read per unreviewed candidate. Reconcile unknown outcomes, never replay.", Actions: []string{"gmail:approved_draft_dispatch"}, Scopes: []string{GmailModifyScope, GmailFullScope}, AnyScope: true, Retry: NonReplayableWrite},
		{Name: "docs_create_document", Description: "Create a Google Doc with structured paragraphs and heading styles in at most two API calls. Does not share it. Returns the created ID even if population fails; never repeat creation blindly.", Actions: []string{"docs:workflow.create"}, Scopes: []string{DocsWriteScope}, Retry: NonReplayableWrite},
		{Name: "slides_create_presentation", Description: "Create a presentation with structured title/body slides in at most two API calls. Uses batched layout and text formatting; does not share or render thumbnails. Returns created ID on partial failure.", Actions: []string{"slides:workflow.create"}, Scopes: []string{SlidesWriteScope}, Retry: NonReplayableWrite},
		{Name: "sheets_create_spreadsheet", Description: "Create a spreadsheet with explicitly typed cells and optional header formatting in one API call. Strings are not interpreted as formulas; formulas require an explicit formula field. Does not share it.", Actions: []string{"sheets:workflow.create"}, Scopes: []string{SheetsWriteScope}, Retry: NonReplayableWrite},
		{Name: "businessprofile_list_accounts", Description: "List the Google Business Profile accounts visible to the selected identity in one bounded page of at most 20 accounts. Returns the upstream next page token and never claims the list is complete.", Actions: []string{"businessprofile:accounts.list"}, Scopes: []string{BusinessManageScope}, Retry: SafeRead},
		{Name: "businessprofile_list_locations", Description: "List locations under one exact Business Profile accounts/{id} parent in one bounded page of at most 100 locations using the narrow read mask name,title,storeCode,websiteUri. Returns the upstream next page token and never claims the list is complete.", Actions: []string{"businessprofile:locations"}, Scopes: []string{BusinessManageScope}, Retry: SafeRead},
		{Name: "businessprofile_get_location", Description: "Read one exact Business Profile locations/{id} with the fixed read mask name,title,storefrontAddress,phoneNumbers,categories,serviceItems,profile,regularHours,websiteUri,openInfo,metadata. One API call; read-only.", Actions: []string{"businessprofile:locations.get"}, Scopes: []string{BusinessManageScope}, Retry: SafeRead},
		{Name: "businessprofile_list_reviews", Description: "List reviews for one exact Business Profile accounts/{id} parent and locations/{id} in one bounded page of at most 50, newest update first: average rating, total review count, and per review the reviewer display name, star rating, comment, create/update time, reply presence and reply text. One API call; read-only, no reply or delete.", Actions: []string{"businessprofile:reviews.list"}, Scopes: []string{BusinessManageScope}, Retry: SafeRead},
		{Name: "businessprofile_fetch_daily_metrics", Description: "Fetch daily Business Profile performance metrics for one exact locations/{id} over a start_date..end_date range shorter than 18 months: CALL_CLICKS, BUSINESS_DIRECTION_REQUESTS and WEBSITE_CLICKS by default, or a chosen subset including the four BUSINESS_IMPRESSIONS_* metrics. Returns per-day values with monthly and range totals. One API call; read-only.", Actions: []string{"businessprofile:performance.fetch"}, Scopes: []string{BusinessManageScope}, Retry: SafeRead},
		{Name: "drive_share_user_silent", Description: "Share one exact Drive file with one individual user as reader, commenter or writer, with notification email always off. Never shares to groups, domains or anyone, never transfers ownership, never sends a message. One API call; requires an explicit write grant; on unknown outcome list permissions before repeating.", Actions: []string{"drive:share.user.silent"}, Scopes: []string{DriveFullScope}, Retry: NonReplayableWrite},
		{Name: "tagmanager_publish_version", Description: "Publish one exact, reviewed Tag Manager container version. Read the live version first and pass its path as expected_live_version; it is the way back. Publishes nothing if another version is live or the reviewed one changed, and answers already_live on a repeat. A publish by someone else between this call's check and its write is not noticed. Changes the live site; requires explicit publish authorization and write grant. At most three API calls before retries; unknown outcome requires reconciliation, never blind replay.", Actions: []string{"tagmanager:reviewed_version_release"}, Scopes: []string{TagManagerReadScope, TagManagerPublishScope}, Retry: NonReplayableWrite},
	}...)

	return append(definitions, mediaDefinitions()...)
}
