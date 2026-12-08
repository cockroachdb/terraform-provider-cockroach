/*
Copyright 2026 The Cockroach Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/netip"
	"regexp"
	"strings"

	"github.com/cockroachdb/cockroach-cloud-sdk-go/v11/pkg/client"
	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

const (
	// serviceAccountID:ip/mask
	serviceAccountAllowlistIDFmt = "%s:%s/%d"
	// The server caps a service account at 200 entries, so one page holds
	// them all.
	serviceAccountAllowlistPaginationLimit = 500
	serviceAccountAllowlistMaxNameLength   = 50
)

var serviceAccountIDRegex = regexp.MustCompile("^" + uuidRegexString + "$")

type serviceAccountAllowlistEntryResource struct {
	provider *provider
}

var _ resource.ResourceWithValidateConfig = &serviceAccountAllowlistEntryResource{}

func (r *serviceAccountAllowlistEntryResource) Schema(
	_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse,
) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "IP range allowed to use the API keys and tokens of a [cockroach_service_account](service_account). " +
			"A service account with no entries accepts requests from any IP; once it has entries, requests from other IPs are refused. " +
			"Requires the service account IP allowlist feature to be enabled for the organization.\n\n" +
			"Entries take effect immediately. If Terraform authenticates as the same service account, keep an entry that covers " +
			"the IP Terraform runs from, give it `lifecycle { create_before_destroy = true }`, and add a `depends_on` on it to " +
			"every other entry, or Terraform can lock itself out.\n\n" +
			"Manage each CIDR in one resource only. To manage an entry that already exists, import it.",
		Attributes: map[string]schema.Attribute{
			"service_account_id": schema.StringAttribute{
				Required:    true,
				Description: "ID of the service account this entry applies to.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
				Validators: []validator.String{
					stringvalidator.RegexMatches(serviceAccountIDRegex, "must be a service account ID (a lowercase UUID)"),
				},
			},
			"cidr_ip": schema.StringAttribute{
				Required: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
				Validators: []validator.String{serviceAccountAllowlistIPValidator{}},
				MarkdownDescription: "IP address component of the [CIDR](https://en.wikipedia.org/wiki/Classless_Inter-Domain_Routing#CIDR_notation) block (IPv4 or IPv6). " +
					"Must be in canonical form with no host bits set.",
			},
			"cidr_mask": schema.Int64Attribute{
				Required: true,
				PlanModifiers: []planmodifier.Int64{
					int64planmodifier.RequiresReplace(),
				},
				Validators:          []validator.Int64{int64validator.Between(0, 128)},
				MarkdownDescription: "Prefix length of the [CIDR](https://en.wikipedia.org/wiki/Classless_Inter-Domain_Routing#CIDR_notation) block (0-32 for IPv4, 0-128 for IPv6).",
			},
			"name": schema.StringAttribute{
				Optional:   true,
				Computed:   true,
				Default:    stringdefault.StaticString(""),
				Validators: []validator.String{stringvalidator.LengthAtMost(serviceAccountAllowlistMaxNameLength)},
				Description: "Human-readable label for this entry, at most 50 bytes. If left unset, the label is cleared, " +
					"including after an import: set it to keep an existing label.",
			},
			"id": schema.StringAttribute{
				Computed: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
				MarkdownDescription: "A unique identifier with format `<service account ID>:<CIDR IP>/<CIDR mask>`.",
			},
		},
	}
}

// ValidateConfig checks that cidr_ip and cidr_mask together form a valid
// range. The rule spans both attributes, so it lives at the resource level.
func (r *serviceAccountAllowlistEntryResource) ValidateConfig(
	ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse,
) {
	var cidrIP types.String
	var cidrMask types.Int64
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("cidr_ip"), &cidrIP)...)
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("cidr_mask"), &cidrMask)...)
	if resp.Diagnostics.HasError() || !IsKnown(cidrIP) || !IsKnown(cidrMask) {
		return
	}
	if attr, err := checkServiceAccountAllowlistRange(cidrIP.ValueString(), cidrMask.ValueInt64()); err != nil {
		resp.Diagnostics.AddAttributeError(path.Root(attr), "Invalid CIDR range", err.Error())
	}
}

func (r *serviceAccountAllowlistEntryResource) Configure(
	_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse,
) {
	if req.ProviderData == nil {
		return
	}
	var ok bool
	if r.provider, ok = req.ProviderData.(*provider); !ok {
		resp.Diagnostics.AddError("Internal provider error",
			fmt.Sprintf("Error in Configure: expected %T but got %T", provider{}, req.ProviderData))
	}
}

func (r *serviceAccountAllowlistEntryResource) Metadata(
	_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse,
) {
	resp.TypeName = req.ProviderTypeName + "_service_account_allow_list_entry"
}

func (r *serviceAccountAllowlistEntryResource) Create(
	ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse,
) {
	if r.provider == nil || !r.provider.configured {
		addConfigureProviderErr(&resp.Diagnostics)
		return
	}

	var plan ServiceAccountAllowlistEntry
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	serviceAccountID := plan.ServiceAccountId.ValueString()
	cidrIP := plan.CidrIp.ValueString()
	cidrMask := int32(plan.CidrMask.ValueInt64())

	// Add overwrites an existing entry for the same CIDR, so check first
	// rather than silently taking over an entry Terraform doesn't manage.
	// The check and the Add are two calls, so an entry added for the same CIDR
	// in between is still overwritten. Closing that race needs a create-only
	// Add on the server.
	existing, httpResp, err := r.findEntry(ctx, serviceAccountID, cidrIP, cidrMask)
	if err != nil {
		if httpResp != nil && httpResp.StatusCode == http.StatusNotFound {
			resp.Diagnostics.AddAttributeError(
				path.Root("service_account_id"),
				"Service account not found",
				fmt.Sprintf("Service account %s is not found or is disabled.", serviceAccountID),
			)
			return
		}
		resp.Diagnostics.AddError(
			"Couldn't retrieve service account allowlist entries",
			fmt.Sprintf("Unexpected error retrieving service account allowlist entries: %s", formatAPIErrorMessage(err)),
		)
		return
	}
	if existing != nil {
		id := fmt.Sprintf(serviceAccountAllowlistIDFmt, serviceAccountID, cidrIP, cidrMask)
		resp.Diagnostics.AddAttributeError(
			path.Root("cidr_ip"),
			"Service account allowlist entry already exists",
			fmt.Sprintf("%s/%d is already on the allowlist of service account %s. To manage it, import it:\n"+
				"terraform import <resource address> %s\n"+
				"After importing, set name in the configuration to the entry's current label, or the next apply clears it.\n\n"+
				"If an entry in this configuration still holds this CIDR (a moved resource, swapped CIDRs, or "+
				"create_before_destroy), see the resource documentation.",
				cidrIP, cidrMask, serviceAccountID, id),
		)
		return
	}

	body := &client.AddServiceAccountIPAllowlistEntryBody{
		CidrIp:   cidrIP,
		CidrMask: cidrMask,
		Name:     ptr(plan.Name.ValueString()),
	}

	traceAPICall("AddServiceAccountIPAllowlistEntry")
	entry, _, err := r.provider.service.AddServiceAccountIPAllowlistEntry(ctx, serviceAccountID, body)
	if err != nil {
		resp.Diagnostics.AddError(
			"Error adding service account allowlist entry",
			fmt.Sprintf("Could not add service account allowlist entry: %s", formatAPIErrorMessage(err)),
		)
		return
	}

	var state ServiceAccountAllowlistEntry
	loadServiceAccountAllowlistEntryToTerraformState(serviceAccountID, entry, &state)
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

func (r *serviceAccountAllowlistEntryResource) Read(
	ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse,
) {
	if r.provider == nil || !r.provider.configured {
		addConfigureProviderErr(&resp.Diagnostics)
		return
	}

	var state ServiceAccountAllowlistEntry
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	serviceAccountID := state.ServiceAccountId.ValueString()
	cidrIP := state.CidrIp.ValueString()
	cidrMask := int32(state.CidrMask.ValueInt64())

	// The state may have come from an import, so list the entries and make
	// sure this one is there.
	entry, httpResp, err := r.findEntry(ctx, serviceAccountID, cidrIP, cidrMask)
	if err != nil {
		if httpResp != nil && httpResp.StatusCode == http.StatusNotFound {
			resp.Diagnostics.AddWarning(
				"Service account not found",
				fmt.Sprintf(
					"Service account %s is not found or is disabled. Removing the allowlist entry from state. "+
						"If the service account was deleted, its allowlist was deleted with it. If Cockroach Labs "+
						"disabled it, the entry stays stored and applies again when it is re-enabled; import it then "+
						"to manage it again.",
					serviceAccountID),
			)
			resp.State.RemoveResource(ctx)
		} else {
			resp.Diagnostics.AddError(
				"Couldn't retrieve service account allowlist entries",
				fmt.Sprintf("Unexpected error retrieving service account allowlist entries: %s", formatAPIErrorMessage(err)),
			)
		}
		return
	}
	if entry != nil {
		loadServiceAccountAllowlistEntryToTerraformState(serviceAccountID, entry, &state)
		resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
		return
	}

	resp.Diagnostics.AddWarning(
		"Couldn't find entry.",
		fmt.Sprintf("This service account's allowlist doesn't contain %s/%d. Removing from state.", cidrIP, cidrMask),
	)
	resp.State.RemoveResource(ctx)
}

func (r *serviceAccountAllowlistEntryResource) Update(
	ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse,
) {
	if r.provider == nil || !r.provider.configured {
		addConfigureProviderErr(&resp.Diagnostics)
		return
	}

	var plan ServiceAccountAllowlistEntry
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Only name can change in place; every other attribute forces replacement.
	serviceAccountID := plan.ServiceAccountId.ValueString()
	body := &client.UpdateServiceAccountIPAllowlistEntryBody{
		Name: ptr(plan.Name.ValueString()),
	}

	traceAPICall("UpdateServiceAccountIPAllowlistEntry")
	entry, _, err := r.provider.service.UpdateServiceAccountIPAllowlistEntry(
		ctx, serviceAccountID, plan.CidrIp.ValueString(), int32(plan.CidrMask.ValueInt64()), body)
	if err != nil {
		resp.Diagnostics.AddError(
			"Error updating service account allowlist entry",
			fmt.Sprintf("Could not update service account allowlist entry: %s", formatAPIErrorMessage(err)),
		)
		return
	}

	var state ServiceAccountAllowlistEntry
	loadServiceAccountAllowlistEntryToTerraformState(serviceAccountID, entry, &state)
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

func (r *serviceAccountAllowlistEntryResource) Delete(
	ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse,
) {
	if r.provider == nil || !r.provider.configured {
		addConfigureProviderErr(&resp.Diagnostics)
		return
	}

	var state ServiceAccountAllowlistEntry
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Deleting a missing entry succeeds, so a 404 means the service account
	// itself is missing or disabled.
	traceAPICall("DeleteServiceAccountIPAllowlistEntry")
	_, httpResp, err := r.provider.service.DeleteServiceAccountIPAllowlistEntry(
		ctx, state.ServiceAccountId.ValueString(), state.CidrIp.ValueString(), int32(state.CidrMask.ValueInt64()))
	if err != nil {
		if httpResp == nil || httpResp.StatusCode != http.StatusNotFound {
			resp.Diagnostics.AddError(
				"Error deleting service account allowlist entry",
				fmt.Sprintf("Could not delete service account allowlist entry: %s", formatAPIErrorMessage(err)),
			)
			return
		}
		resp.Diagnostics.AddWarning(
			"Service account not found",
			fmt.Sprintf(
				"Service account %s is not found or is disabled. If it was deleted, its allowlist was deleted "+
					"with it. If Cockroach Labs disabled it, the entry %s/%d stays stored and applies again "+
					"when the service account is re-enabled.",
				state.ServiceAccountId.ValueString(), state.CidrIp.ValueString(), state.CidrMask.ValueInt64()),
		)
	}

	resp.State.RemoveResource(ctx)
}

func (r *serviceAccountAllowlistEntryResource) ImportState(
	ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse,
) {
	serviceAccountID, prefix, err := parseServiceAccountAllowlistID(req.ID)
	if err != nil {
		resp.Diagnostics.AddError(
			"Invalid service account allowlist entry ID format",
			fmt.Sprintf(`When importing a service account allowlist entry, the ID field should follow the format `+
				`"<service account ID>:<CIDR IP>/<CIDR mask>": %s`, err),
		)
		return
	}

	// Read fills in the rest of the state.
	entry := ServiceAccountAllowlistEntry{
		ServiceAccountId: types.StringValue(serviceAccountID),
		CidrIp:           types.StringValue(prefix.Addr().String()),
		CidrMask:         types.Int64Value(int64(prefix.Bits())),
		ID:               types.StringValue(req.ID),
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &entry)...)
}

// findEntry pages through the service account's allowlist and returns the
// entry for cidrIP/cidrMask, or nil if there is none.
func (r *serviceAccountAllowlistEntryResource) findEntry(
	ctx context.Context, serviceAccountID, cidrIP string, cidrMask int32,
) (*client.ServiceAccountIPAllowlistEntry, *http.Response, error) {
	var page string
	limit := int32(serviceAccountAllowlistPaginationLimit)
	seen := map[string]bool{}
	for {
		traceAPICall("ListServiceAccountIPAllowlistEntries")
		apiResp, httpResp, err := r.provider.service.ListServiceAccountIPAllowlistEntries(
			ctx, serviceAccountID, &client.ListServiceAccountIPAllowlistEntriesOptions{
				PaginationPage:  &page,
				PaginationLimit: &limit,
			},
		)
		if err != nil {
			return nil, httpResp, err
		}
		for _, e := range apiResp.GetEntries() {
			if e.GetCidrIp() == cidrIP && e.GetCidrMask() == cidrMask {
				return &e, httpResp, nil
			}
		}
		pagination := apiResp.GetPagination()
		if pagination.NextPage == nil || *pagination.NextPage == "" {
			return nil, httpResp, nil
		}
		seen[page] = true
		if seen[*pagination.NextPage] {
			return nil, httpResp, fmt.Errorf("listing returned page %q twice", *pagination.NextPage)
		}
		page = *pagination.NextPage
	}
}

func loadServiceAccountAllowlistEntryToTerraformState(
	serviceAccountID string, entry *client.ServiceAccountIPAllowlistEntry, state *ServiceAccountAllowlistEntry,
) {
	state.ID = types.StringValue(fmt.Sprintf(serviceAccountAllowlistIDFmt,
		serviceAccountID, entry.GetCidrIp(), entry.GetCidrMask()))
	state.ServiceAccountId = types.StringValue(serviceAccountID)
	state.CidrIp = types.StringValue(entry.GetCidrIp())
	state.CidrMask = types.Int64Value(int64(entry.GetCidrMask()))
	state.Name = types.StringValue(entry.GetName())
}

// checkServiceAccountAllowlistIP rejects any IP the server would store in a
// different form, which would otherwise show up as a perpetual diff or an
// inconsistent result after apply.
func checkServiceAccountAllowlistIP(ip string) error {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return fmt.Errorf("%q is not a valid IPv4 or IPv6 address", ip)
	}
	if addr.Zone() != "" {
		return fmt.Errorf("%q has an IPv6 zone, which is not supported", ip)
	}
	if addr.Is4In6() {
		return fmt.Errorf("%q is an IPv4-mapped IPv6 address, which the server stores as IPv4: use cidr_ip %q, "+
			"with cidr_mask reduced by 96 (a mask below 96 has no IPv4 equivalent)", ip, addr.Unmap())
	}
	if canonical := addr.String(); canonical != ip {
		return fmt.Errorf("%q is not in canonical form; use %q instead", ip, canonical)
	}
	return nil
}

// checkServiceAccountAllowlistRange rejects a mask too long for the address
// family, and an address with host bits set, so both fail at plan time rather
// than as a server error at apply. It returns the attribute to fix: cidr_mask
// for an out-of-range mask, cidr_ip for host bits. An IP the cidr_ip validator
// rejects, or a mask outside 0-128, passes: the attribute validators report
// those, so each problem is reported once.
func checkServiceAccountAllowlistRange(ip string, mask int64) (string, error) {
	addr, err := netip.ParseAddr(ip)
	if err != nil || checkServiceAccountAllowlistIP(ip) != nil || mask < 0 || mask > 128 {
		return "", nil
	}
	if mask > int64(addr.BitLen()) {
		return "cidr_mask", fmt.Errorf("cidr_mask %d is out of range for %s: use 0 to %d", mask, ip, addr.BitLen())
	}
	if masked := netip.PrefixFrom(addr, int(mask)).Masked().Addr(); masked != addr {
		return "cidr_ip", fmt.Errorf("%s/%d has host bits set: use cidr_ip %q for this range", ip, mask, masked)
	}
	return "", nil
}

// parseServiceAccountAllowlistID splits "<service account ID>:<CIDR IP>/<CIDR
// mask>". It cuts at the first colon: a UUID has none, but an IPv6 address
// does.
func parseServiceAccountAllowlistID(id string) (string, netip.Prefix, error) {
	serviceAccountID, cidr, ok := strings.Cut(id, ":")
	if !ok {
		return "", netip.Prefix{}, fmt.Errorf("missing ':' after the service account ID")
	}
	if !serviceAccountIDRegex.MatchString(serviceAccountID) {
		return "", netip.Prefix{}, fmt.Errorf("%q is not a valid service account ID", serviceAccountID)
	}
	ip, _, ok := strings.Cut(cidr, "/")
	if !ok {
		return "", netip.Prefix{}, fmt.Errorf("missing '/<CIDR mask>' in %q", cidr)
	}
	if err := checkServiceAccountAllowlistIP(ip); err != nil {
		return "", netip.Prefix{}, err
	}
	prefix, err := netip.ParsePrefix(cidr)
	if err != nil {
		return "", netip.Prefix{}, fmt.Errorf("%q is not a valid CIDR range", cidr)
	}
	if _, err := checkServiceAccountAllowlistRange(ip, int64(prefix.Bits())); err != nil {
		return "", netip.Prefix{}, err
	}
	return serviceAccountID, prefix, nil
}

type serviceAccountAllowlistIPValidator struct{}

func (serviceAccountAllowlistIPValidator) Description(context.Context) string {
	return "value must be an IPv4 or IPv6 address in canonical form"
}

func (v serviceAccountAllowlistIPValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (serviceAccountAllowlistIPValidator) ValidateString(
	_ context.Context, req validator.StringRequest, resp *validator.StringResponse,
) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if err := checkServiceAccountAllowlistIP(req.ConfigValue.ValueString()); err != nil {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid CIDR IP", err.Error())
	}
}

func NewServiceAccountAllowlistEntryResource() resource.Resource {
	return &serviceAccountAllowlistEntryResource{}
}
