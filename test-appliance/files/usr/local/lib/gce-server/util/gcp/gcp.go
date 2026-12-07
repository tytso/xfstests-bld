/*
Package gcp deals with Google Cloud APIs and config file parsing.

Files included in this package:

	gcp.go: 	Interface for GCP manipulation.
	config.go: 	Parse config files into dicts.
*/
package gcp

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"

	"cloud.google.com/go/storage"
	"golang.org/x/net/context"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/compute/v1"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
)

// Service holds the API clients for Google Cloud Platform.
type Service struct {
	ctx     context.Context
	cancel  context.CancelFunc
	service *compute.Service
	bucket  *storage.BucketHandle
}

// NewService launches a new GCP service client.
// If gsBucket is not empty, launches a new GS client as well.
func NewService(gsBucket string) (*Service, error) {
	gce := Service{}
	gce.ctx, gce.cancel = context.WithCancel(context.Background())
	client, err := google.DefaultClient(gce.ctx, compute.CloudPlatformScope)
	if err != nil {
		return nil, err
	}
	s, err := compute.New(client)
	if err != nil {
		return nil, err
	}
	gce.service = s

	gsclient, err := storage.NewClient(gce.ctx)
	if err != nil {
		return nil, err
	}

	if gsBucket != "" {
		gce.bucket = gsclient.Bucket(gsBucket)
		_, err = gce.bucket.Attrs(gce.ctx)
		if err != nil {
			return nil, err
		}
	}
	return &gce, nil
}

// Close cancels the context to close the GCP service client.
func (gce *Service) Close() {
	gce.cancel()
}

// GetSerialPortOutput returns the serial port output for an instance.
// Requires the starting offset of desired output. Returns the new offset.
func (gce *Service) GetSerialPortOutput(projID string, zone string, instance string, start int64) (*compute.SerialPortOutput, error) {
	call := gce.service.Instances.GetSerialPortOutput(projID, zone, instance)
	call = call.Start(start)
	return call.Context(gce.ctx).Do()
}

// GetInstanceInfo returns the info about an instance.
func (gce *Service) GetInstanceInfo(projID string, zone string, instance string) (*compute.Instance, error) {
	return gce.service.Instances.Get(projID, zone, instance).Context(gce.ctx).Do()
}

// SetMetadata sets the metadata for an instance.
func (gce *Service) SetMetadata(projID string, zone string, instance string, metadata *compute.Metadata) error {
	_, err := gce.service.Instances.SetMetadata(projID, zone, instance, metadata).Context(gce.ctx).Do()
	return err
}

// DeleteInstance deletes an instance.
func (gce *Service) DeleteInstance(projID string, zone string, instance string) error {
	_, err := gce.service.Instances.Delete(projID, zone, instance).Context(gce.ctx).Do()
	return err
}

func (gce *Service) waitZoneOperation(projID string, zone string, opName string) error {
	for {
		op, err := gce.service.ZoneOperations.Wait(projID, zone, opName).Context(gce.ctx).Do()
		if err != nil {
			return err
		}
		if op.Status == "DONE" {
			if op.Error != nil && len(op.Error.Errors) > 0 {
				msgs := make([]string, 0, len(op.Error.Errors))
				for _, e := range op.Error.Errors {
					msgs = append(msgs, fmt.Sprintf("%s: %s", e.Code, e.Message))
				}
				return fmt.Errorf("zone operation %s failed: %s", opName, strings.Join(msgs, "; "))
			}
			return nil
		}
	}
}

// SetDiskAutoDelete sets the auto-delete flag on an attached disk and waits
// for the zonal compute operation to complete.
func (gce *Service) SetDiskAutoDelete(projID string, zone string, instance string, deviceName string, autoDelete bool) error {
	op, err := gce.service.Instances.SetDiskAutoDelete(projID, zone, instance, autoDelete, deviceName).Context(gce.ctx).Do()
	if err != nil {
		return err
	}
	if op != nil && op.Name != "" && op.Status != "DONE" {
		return gce.waitZoneOperation(projID, zone, op.Name)
	}
	if op != nil && op.Error != nil && len(op.Error.Errors) > 0 {
		msgs := make([]string, 0, len(op.Error.Errors))
		for _, e := range op.Error.Errors {
			msgs = append(msgs, fmt.Sprintf("%s: %s", e.Code, e.Message))
		}
		return fmt.Errorf("setDiskAutoDelete failed: %s", strings.Join(msgs, "; "))
	}
	return nil
}

func (gce *Service) getRegionInfo(projID string, region string) (*compute.Region, error) {
	return gce.service.Regions.Get(projID, region).Context(gce.ctx).Do()
}

func (gce *Service) getAllRegionsInfo(projID string) ([]*compute.Region, error) {
	allRegions := []*compute.Region{}
	req := gce.service.Regions.List(projID)
	err := req.Pages(gce.ctx, func(page *compute.RegionList) error {
		allRegions = append(allRegions, page.Items...)
		return nil
	})
	return allRegions, err
}

func (gce *Service) getZoneInfo(projID string, zone string) (*compute.Zone, error) {
	return gce.service.Zones.Get(projID, zone).Context(gce.ctx).Do()
}

func (gce *Service) getAllZonesInfo(projID string) ([]*compute.Zone, error) {
	allZones := []*compute.Zone{}
	req := gce.service.Zones.List(projID)
	err := req.Pages(gce.ctx, func(page *compute.ZoneList) error {
		allZones = append(allZones, page.Items...)
		return nil
	})
	return allZones, err
}

// GetRegionQuota returns raw remaining regional quotas and all UP zones for a
// single GCE region.
func (gce *Service) GetRegionQuota(projID string, region string) (*RegionQuota, error) {
	regionInfo, err := gce.getRegionInfo(projID, region)
	if err != nil {
		return nil, err
	}
	var upZones []string
	for _, zoneURL := range regionInfo.Zones {
		zoneName := lastURLSegment(zoneURL)
		zoneInfo, err := gce.getZoneInfo(projID, zoneName)
		if err != nil {
			return nil, err
		}
		if zoneInfo.Status == "UP" {
			upZones = append(upZones, zoneInfo.Name)
		}
	}
	if len(upZones) == 0 {
		return nil, fmt.Errorf("GCE region %s has no available zones", region)
	}
	return RegionQuotaFromCompute(regionInfo, upZones), nil
}

// GetAllRegionsQuota returns raw remaining quotas and UP zones for every
// available region in the project using two bulk list calls (Regions.List and
// Zones.List).
func (gce *Service) GetAllRegionsQuota(projID string) ([]*RegionQuota, error) {
	allRegions, err := gce.getAllRegionsInfo(projID)
	if err != nil {
		return nil, err
	}
	allZones, err := gce.getAllZonesInfo(projID)
	if err != nil {
		return nil, err
	}

	upZonesByRegion := make(map[string][]string)
	for _, z := range allZones {
		if z == nil || z.Status != "UP" {
			continue
		}
		reg := lastURLSegment(z.Region)
		if reg == "" {
			continue
		}
		upZonesByRegion[reg] = append(upZonesByRegion[reg], z.Name)
	}

	quotas := make([]*RegionQuota, 0, len(allRegions))
	for _, region := range allRegions {
		if region == nil || region.Status != "UP" {
			continue
		}
		zones := upZonesByRegion[region.Name]
		if len(zones) == 0 {
			continue
		}
		quotas = append(quotas, RegionQuotaFromCompute(region, zones))
	}
	sort.Slice(quotas, func(i, j int) bool {
		return quotas[i].Region < quotas[j].Region
	})
	return quotas, nil
}

// GetProjectQuotas returns project-level global quotas (such as
// CPUS_ALL_REGIONS).
func (gce *Service) GetProjectQuotas(projID string) (map[string]MetricQuota, error) {
	proj, err := gce.service.Projects.Get(projID).Context(gce.ctx).Do()
	if err != nil {
		return nil, err
	}
	return QuotasFromCompute(proj.Quotas), nil
}

// GetMachineTypes returns CPU, memory, and per-zone availability for each
// requested GCE machine type (predefined or custom) across the entire project.
func (gce *Service) GetMachineTypes(projID string, names []string) (map[string]*MachineTypeInfo, error) {
	result := make(map[string]*MachineTypeInfo)
	seen := make(map[string]bool)
	var stdNames []string
	type customSpec struct {
		name   string
		family string
		cpus   int
		memMB  int
	}
	var customs []customSpec

	for _, name := range names {
		if name == "" || seen[name] {
			continue
		}
		if !isSafeMachineTypeName(name) {
			return nil, fmt.Errorf("invalid GCE machine type name %q", name)
		}
		seen[name] = true
		if fam, cpus, memMB, ok := ParseCustomMachineType(name); ok {
			customs = append(customs, customSpec{name: name, family: fam, cpus: cpus, memMB: memMB})
		} else {
			stdNames = append(stdNames, name)
		}
	}

	if len(stdNames) > 0 {
		sort.Strings(stdNames)
		req := gce.service.MachineTypes.AggregatedList(projID).Filter(buildExactNameFilter(stdNames))
		err := req.Pages(gce.ctx, func(page *compute.MachineTypeAggregatedList) error {
			for scope, scoped := range page.Items {
				scopeZone := strings.TrimPrefix(scope, "zones/")
				for _, mt := range scoped.MachineTypes {
					if isMachineTypeUnavailable(mt) {
						continue
					}
					zone := mt.Zone
					if zone == "" {
						zone = scopeZone
					}
					info, exists := result[mt.Name]
					if !exists {
						info = &MachineTypeInfo{
							Name:     mt.Name,
							Family:   MachineTypeFamily(mt.Name),
							CPUs:     int(mt.GuestCpus),
							MemoryMB: int(mt.MemoryMb),
							Zones:    make(map[string]bool),
						}
						result[mt.Name] = info
					}
					if zone != "" {
						info.Zones[zone] = true
					}
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}

	if len(customs) > 0 {
		famZones := make(map[string]map[string]bool)
		for _, cs := range customs {
			if _, ok := famZones[cs.family]; ok {
				continue
			}
			zones := make(map[string]bool)
			filter := fmt.Sprintf(`name eq "%s-standard-.*"`, strings.ToLower(cs.family))
			req := gce.service.MachineTypes.AggregatedList(projID).Filter(filter)
			err := req.Pages(gce.ctx, func(page *compute.MachineTypeAggregatedList) error {
				for scope, scoped := range page.Items {
					scopeZone := strings.TrimPrefix(scope, "zones/")
					for _, mt := range scoped.MachineTypes {
						if isMachineTypeUnavailable(mt) {
							continue
						}
						zone := mt.Zone
						if zone == "" {
							zone = scopeZone
						}
						if zone != "" {
							zones[zone] = true
						}
					}
				}
				return nil
			})
			if err != nil {
				return nil, err
			}
			famZones[cs.family] = zones
		}
		for _, cs := range customs {
			zonesCopy := make(map[string]bool, len(famZones[cs.family]))
			for z := range famZones[cs.family] {
				zonesCopy[z] = true
			}
			if len(zonesCopy) > 0 {
				result[cs.name] = &MachineTypeInfo{
					Name:     cs.name,
					Family:   cs.family,
					CPUs:     cs.cpus,
					MemoryMB: cs.memMB,
					Zones:    zonesCopy,
				}
			}
		}
	}

	return result, nil
}

// GetMachineTypesInZone returns CPU, memory, and availability information for
// each requested machine type within a single GCE zone.
func (gce *Service) GetMachineTypesInZone(projID string, zone string, names []string) (map[string]*MachineTypeInfo, error) {
	result := make(map[string]*MachineTypeInfo)
	seen := make(map[string]bool)
	famAvail := make(map[string]bool)

	for _, name := range names {
		if name == "" || seen[name] {
			continue
		}
		if !isSafeMachineTypeName(name) {
			return nil, fmt.Errorf("invalid GCE machine type name %q", name)
		}
		seen[name] = true
		if fam, cpus, memMB, ok := ParseCustomMachineType(name); ok {
			avail, checked := famAvail[fam]
			if !checked {
				filter := fmt.Sprintf(`name eq "%s-standard-.*"`, strings.ToLower(fam))
				list, err := gce.service.MachineTypes.List(projID, zone).Filter(filter).Context(gce.ctx).Do()
				if err != nil {
					return nil, err
				}
				for _, mt := range list.Items {
					if !isMachineTypeUnavailable(mt) {
						avail = true
						break
					}
				}
				famAvail[fam] = avail
			}
			if avail {
				result[name] = &MachineTypeInfo{
					Name:     name,
					Family:   fam,
					CPUs:     cpus,
					MemoryMB: memMB,
					Zones:    map[string]bool{zone: true},
				}
			}
			continue
		}

		mt, err := gce.service.MachineTypes.Get(projID, zone, name).Context(gce.ctx).Do()
		if err != nil {
			if NotFound(err) {
				continue
			}
			return nil, err
		}
		if isMachineTypeUnavailable(mt) {
			continue
		}
		result[name] = &MachineTypeInfo{
			Name:     mt.Name,
			Family:   MachineTypeFamily(mt.Name),
			CPUs:     int(mt.GuestCpus),
			MemoryMB: int(mt.MemoryMb),
			Zones:    map[string]bool{zone: true},
		}
	}

	return result, nil
}

// getFiles returns an iterator for all files with a matching path prefix on GS.
func (gce *Service) getFiles(prefix string) (*storage.ObjectIterator, error) {
	if gce.bucket == nil {
		return nil, fmt.Errorf("GS client is not initialized")
	}
	query := &storage.Query{Prefix: prefix}
	it := gce.bucket.Objects(gce.ctx, query)
	return it, nil
}

// DeleteFiles removes all files with a matching path prefix on GS.
func (gce *Service) DeleteFiles(prefix string) (int, error) {
	it, err := gce.getFiles(prefix)
	if err != nil {
		return 0, err
	}

	count := 0
	for {
		objAttrs, err := it.Next()
		if err != nil {
			if err == iterator.Done {
				break
			} else {
				return 0, err
			}
		}
		err = gce.bucket.Object(objAttrs.Name).Delete(gce.ctx)
		if err != nil {
			return 0, err
		}
		count++
	}
	return count, nil
}

// GetFileNames returns a slice of file names with a matching path prefix on GS.
func (gce *Service) GetFileNames(prefix string) ([]string, error) {
	names := []string{}
	it, err := gce.getFiles(prefix)
	if err != nil {
		return names, err
	}

	for {
		objAttrs, err := it.Next()
		if err != nil {
			if err == iterator.Done {
				break
			} else {
				return names, err
			}
		}
		names = append(names, objAttrs.Name)
	}
	return names, nil
}

// UploadFile uploads a local file or directory to GS.
func (gce *Service) UploadFile(localPath string, gsPath string) error {
	if gce.bucket == nil {
		return fmt.Errorf("GS client is not initialized")
	}
	obj := gce.bucket.Object(gsPath)
	w := obj.NewWriter(gce.ctx)
	defer w.Close()
	file, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer file.Close()

	_, err = io.Copy(w, file)
	if err != nil {
		return err
	}

	return nil
}

// ReadObject downloads up to maxBytes from a GCS object in the service's bucket.
// Returns storage.ErrObjectNotExist if the object does not exist.
func (gce *Service) ReadObject(gsPath string, maxBytes int64) ([]byte, error) {
	if gce.bucket == nil {
		return nil, fmt.Errorf("GS client is not initialized")
	}
	r, err := gce.bucket.Object(gsPath).NewReader(gce.ctx)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	if maxBytes > 0 {
		data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
		if err != nil {
			return nil, err
		}
		if int64(len(data)) > maxBytes {
			return nil, fmt.Errorf("object %s exceeds maximum size of %d bytes", gsPath, maxBytes)
		}
		return data, nil
	}
	return io.ReadAll(r)
}

// ErrObjectNotExist is re-exported so callers outside util/gcp do not need
// a direct dependency on cloud.google.com/go/storage.
var ErrObjectNotExist = storage.ErrObjectNotExist

// IsObjectNotExist reports whether err indicates a missing GCS object.
func IsObjectNotExist(err error) bool {
	return err != nil && errors.Is(err, storage.ErrObjectNotExist)
}

// NotFound returns true if err is 404 not found.
func NotFound(err error) bool {
	if err != nil {
		if e, ok := err.(*googleapi.Error); ok && e.Code == http.StatusNotFound {
			return true
		}
	}
	return false
}

func (gce *Service) ResetVM(project string, zone string, instance string) error {
	instancesService := compute.NewInstancesService(gce.service)
	call := instancesService.Reset(project, zone, instance)
	_, err := call.Do()
	return err
}

func (gce *Service) StartVM(project string, zone string, instance string) error {
	instancesService := compute.NewInstancesService(gce.service)
	call := instancesService.Start(project, zone, instance)
	_, err := call.Do()
	return err
}
