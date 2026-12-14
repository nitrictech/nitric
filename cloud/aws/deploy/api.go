// Copyright Nitric Pty Ltd.
//
// SPDX-License-Identifier: Apache-2.0
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at:
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package deploy

import (
	"encoding/json"
	"fmt"

	"github.com/getkin/kin-openapi/openapi3"
	common_domain "github.com/nitrictech/nitric/cloud/aws/common/resources"
	"github.com/nitrictech/nitric/cloud/common/deploy/resources"
	"github.com/nitrictech/nitric/cloud/common/deploy/tags"
	"github.com/nitrictech/nitric/core/pkg/help"
	deploymentspb "github.com/nitrictech/nitric/core/pkg/proto/deployments/v1"
	"github.com/pulumi/pulumi-aws/sdk/v5/go/aws/apigatewayv2"
	"github.com/pulumi/pulumi-aws/sdk/v5/go/aws/lambda"
	"github.com/pulumi/pulumi-aws/sdk/v5/go/aws/route53"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
)

func awsOperation(op *openapi3.Operation, funcs map[string]string) *openapi3.Operation {
	if op == nil {
		return nil
	}

	name := ""

	if v, ok := op.Extensions["x-nitric-target"]; ok {
		targetMap, isMap := v.(map[string]any)
		if isMap {
			name = targetMap["name"].(string)
		}
	}

	if name == "" {
		return nil
	}

	if _, ok := funcs[name]; !ok {
		return nil
	}

	arn := funcs[name]

	op.Extensions["x-amazon-apigateway-integration"] = map[string]string{
		"type":                 "aws_proxy",
		"httpMethod":           "POST",
		"payloadFormatVersion": "2.0",
		"uri":                  arn,
	}

	return op
}

type nameArnPair struct {
	name      string
	invokeArn string
}

func (a *NitricAwsPulumiProvider) Api(ctx *pulumi.Context, parent pulumi.Resource, name string, config *deploymentspb.Api) error {
	opts := []pulumi.ResourceOption{pulumi.Parent(parent)}

	additionalApiConfig := a.AwsConfig.Apis[name]

	if config.GetOpenapi() == "" {
		return fmt.Errorf("aws provider can only deploy OpenAPI specs")
	}

	openapiDoc := &openapi3.T{}
	err := openapiDoc.UnmarshalJSON([]byte(config.GetOpenapi()))
	if err != nil {
		return fmt.Errorf("invalid document supplied for api: %s", name)
	}

	// augment open api spec with AWS specific security extensions
	if openapiDoc.Components.SecuritySchemes != nil {
		// Start translating to AWS centric security schemes
		for _, scheme := range openapiDoc.Components.SecuritySchemes {
			// implement OpenIDConnect security
			if scheme.Value.Type == "openIdConnect" {
				// We need to extract audience values as well
				// lets use an extension to store these with the document
				audiences := scheme.Value.Extensions["x-nitric-audiences"]

				if scheme.Value.Extensions == nil {
					scheme.Value.Extensions = map[string]interface{}{}
				}

				// Augment extensions with aws specific extensions
				scheme.Value.Extensions["x-amazon-apigateway-authorizer"] = map[string]interface{}{
					"type": "jwt",
					"jwtConfiguration": map[string]interface{}{
						"audience": audiences,
					},
					"identitySource": "$request.header.Authorization",
				}
			} else {
				return fmt.Errorf("unsupported security definition supplied")
			}
		}
	}

	nitricServiceTargets := map[string]*lambda.Function{}
	for _, p := range openapiDoc.Paths.Map() {
		for _, op := range p.Operations() {
			if v, ok := op.Extensions["x-nitric-target"]; ok {
				if targetMap, isMap := v.(map[string]any); isMap {
					serviceName := targetMap["name"].(string)

					lambda, ok := a.Lambdas[serviceName]
					if !ok {
						return fmt.Errorf("service %s is registered for path %s on API %s, but that service does not exist in the project", serviceName, op.OperationID, name)
					}

					nitricServiceTargets[serviceName] = lambda
				}
			}
		}
	}

	nameArnPairs := make([]interface{}, 0, len(a.Lambdas))

	// collect name arn pairs for output iteration
	for k, v := range nitricServiceTargets {
		nameArnPairs = append(nameArnPairs, pulumi.All(k, v.InvokeArn).ApplyT(func(args []interface{}) nameArnPair {
			name := args[0].(string)
			arn := args[1].(string)

			return nameArnPair{
				name:      name,
				invokeArn: arn,
			}
		}))
	}

	// get description
	description := fmt.Sprintf("Nitric API Gateway for %s", a.StackId)

	if additionalApiConfig != nil && additionalApiConfig.Description != "" {
		description = additionalApiConfig.Description
	}

	openapiDoc.Info.Description = description

	apiGatewayTags := tags.Tags(a.StackId, name, resources.API)

	doc := pulumi.All(nameArnPairs...).ApplyT(func(pairs []interface{}) (string, error) {
		naps := make(map[string]string)

		for _, p := range pairs {
			if pair, ok := p.(nameArnPair); ok {
				naps[pair.name] = pair.invokeArn
			} else {
				// This error shouldn't occur.
				return "", fmt.Errorf("failed to resolve lambda ARN for api %s, invalid name ARN pair value %T %v, %s", name, p, p, help.BugInNitricHelpText())
			}
		}

		for k, p := range openapiDoc.Paths.Map() {
			p.Get = awsOperation(p.Get, naps)
			p.Post = awsOperation(p.Post, naps)
			p.Patch = awsOperation(p.Patch, naps)
			p.Put = awsOperation(p.Put, naps)
			p.Delete = awsOperation(p.Delete, naps)
			p.Options = awsOperation(p.Options, naps)
			openapiDoc.Paths.Set(k, p)
		}

		// Important: AWS will use these on the first deployment, but not subsequent updates
		// subsequent updates use the tags provided to Pulumi below.
		for n, v := range apiGatewayTags {
			openapiDoc.Tags = append(openapiDoc.Tags, &openapi3.Tag{
				Name:       n,
				Extensions: map[string]interface{}{"x-amazon-apigateway-tag-value": v},
			})
		}

		// augment the api specs with security definitions where available
		b, err := json.Marshal(openapiDoc)
		if err != nil {
			return "", err
		}

		return string(b), nil
	}).(pulumi.StringOutput)

	a.Apis[name], err = apigatewayv2.NewApi(ctx, name, &apigatewayv2.ApiArgs{
		Body:        doc,
		Description: pulumi.String(description),
		// Name fixed to title in the spec, if these mismatch the name will change on the second deployment.
		Name:           pulumi.String(openapiDoc.Info.Title),
		ProtocolType:   pulumi.String("HTTP"),
		Tags:           pulumi.ToStringMap(apiGatewayTags),
		FailOnWarnings: pulumi.Bool(true),
	}, opts...)
	if err != nil {
		return err
	}

	apiStage, err := apigatewayv2.NewStage(ctx, name+"DefaultStage", &apigatewayv2.StageArgs{
		AutoDeploy: pulumi.BoolPtr(true),
		Name:       pulumi.String("$default"),
		ApiId:      a.Apis[name].ID(),
		// Tags:       pulumi.ToStringMap(common.Tags(args.StackID, name+"DefaultStage", resources.API)),
	}, opts...)
	if err != nil {
		return err
	}

	// Generate permissions enabling the API Gateway to invoke the functions it targets
	for fName, fun := range nitricServiceTargets {
		_, err = lambda.NewPermission(ctx, name+fName, &lambda.PermissionArgs{
			Function:  fun.Name,
			Action:    pulumi.String("lambda:InvokeFunction"),
			Principal: pulumi.String("apigateway.amazonaws.com"),
			SourceArn: pulumi.Sprintf("%s/*/*/*", a.Apis[name].ExecutionArn),
		}, opts...)
		if err != nil {
			return err
		}
	}

	endPoint := a.Apis[name].ApiEndpoint.ApplyT(func(ep string) string {
		return ep
	}).(pulumi.StringInput)

	if additionalApiConfig != nil {
		// For each specified domain name
		for _, domainName := range a.AwsConfig.Apis[name].Domains {
			err = a.createApiDomainName(ctx, name, domainName, apiStage, a.Apis[name])
			if err != nil {
				return err
			}
		}
	}

	ctx.Export("api:"+name, endPoint)

	return nil
}

func (a *NitricAwsPulumiProvider) createApiDomainName(ctx *pulumi.Context, name string, domainName string, stage *apigatewayv2.Stage, api *apigatewayv2.Api) error {
	domain, err := a.newPulumiDomainName(ctx, domainArgs{
		DomainName: domainName,
		// Required for backwards compatibility with provider versions < 1.26.1
		AliasName: name,
	})
	if err != nil {
		return err
	}

	// Create a domain name if one has been requested
	apiDomainName, err := apigatewayv2.NewDomainName(ctx, fmt.Sprintf("%s-%s", name, domainName), &apigatewayv2.DomainNameArgs{
		DomainName: pulumi.String(domainName),
		DomainNameConfiguration: &apigatewayv2.DomainNameDomainNameConfigurationArgs{
			EndpointType:   pulumi.String("REGIONAL"),
			SecurityPolicy: pulumi.String("TLS_1_2"),
			CertificateArn: domain.CertificateValidation.CertificateArn,
		},
	}, pulumi.Parent(domain))
	if err != nil {
		return err
	}

	// Create an API mapping for the new domain name
	_, err = apigatewayv2.NewApiMapping(ctx, fmt.Sprintf("%s-%s", name, domainName), &apigatewayv2.ApiMappingArgs{
		ApiId:      api.ID(),
		DomainName: apiDomainName.DomainName,
		Stage:      stage.Name,
	}, pulumi.DependsOn([]pulumi.Resource{stage}), pulumi.Parent(domain))
	if err != nil {
		return err
	}

	subdomainName := common_domain.GetARecordLabel(domain.ZoneLookup)

	// Create a DNS record for the domain name that maps to the APIs
	// regional endpoint
	_, err = route53.NewRecord(ctx, fmt.Sprintf("%s-%s-dnsrecord", name, domainName), &route53.RecordArgs{
		ZoneId: pulumi.String(domain.ZoneLookup.ZoneID),
		Type:   pulumi.String("A"),
		Name:   pulumi.String(subdomainName),
		Aliases: &route53.RecordAliasArray{
			&route53.RecordAliasArgs{
				// The target of the A record
				Name:                 apiDomainName.DomainNameConfiguration.TargetDomainName().Elem(),
				ZoneId:               apiDomainName.DomainNameConfiguration.HostedZoneId().Elem(),
				EvaluateTargetHealth: pulumi.Bool(false),
			},
		},
	}, pulumi.Parent(domain))
	if err != nil {
		return err
	}

	return nil
}
